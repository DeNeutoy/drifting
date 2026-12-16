# Drifting - Architecture

A local-first, S3-streamed flight recorder for OpenTelemetry traces and logs.

## Overview

Two workflows in one static Go binary (`drifting`) connected by SQLite + S3 - no ingest server, Postgres, ClickHouse, or custom SDK required:

```
Producer (two modes)                        Viewer / Operator Terminal
┌──────────────────────────────┐            ┌──────────────────────────────┐
│  1. drifting run -- <cmd>    │            │  drifting tail / ls / export │
│     ephemeral OTLP (:0) +    │            │   ├─ S3 syncer               │
│     stdout/stderr + git diff │            │   │   ├─ live: Litestream    │
│     + CPU/RSS + Litestream   │            │   │   └─ done: plain .db GET │
│                              │            │   ├─ live terminal stream    │
│  2. drifting daemon (:4318)  │            │   └─ Perfetto JSON exporter  │
│     shared OTLP/HTTP +       │            └──────────────┬───────────────┘
│     Unix socket + Litestream │                           │ sync / download
│          │                   │                           ▼
│          ▼                   │            ┌──────────────────────────────┐
│  trace.db (SQLite WAL) ──────┼───────────►│  S3 / R2 / GCS               │
└──────────────────────────────┘  WAL + .db │  <prefix>/<session>/<run>/   │
                                            │   ├─ live/trace.db (WAL)     │
                                            │   ├─ trace.db (finalized)    │
                                            │   └─ meta.json               │
                                            └──────────────────────────────┘
```

## Session / Run Model

Rather than mutating a single SQLite file across days (which causes cross-machine conflicts and makes forking hard), Drifting separates **logical sessions** from **physical execution runs**, using a browser-style inactivity window (`--session-timeout`, default `2m`):

| Level | Meaning | Storage path |
|---|---|---|
| **`session_id`** | Logical conversation or task (resumable across days, forkable) | `<sessions>/<session_id>/` |
| **`run_id`** | Continuous activity window; immutable once finalized | `<sessions>/<session_id>/<run_id>/trace.db` |
| **`parent_run_id`** | Lineage pointer to the prior run (or explicit fork target) | Stored in `meta.json` & `session_info` |
| **`trace_id` / `span_id`** | Standard OTel traces, spans, and correlated logs | Rows in `spans` & `logs` |

**Session routing priority on OTLP requests:**
1. URL path `/s/{session_id}/v1/{traces,logs}` (or `/r/{run_id}/v1/{traces,logs}` to pin a specific run)
2. Header `X-Drifting-Session` (or `X-Drifting-Run`)
3. OTel resource/span/log attributes: `session.id`, `gen_ai.conversation.id`
4. Fallback: `service.name` (or `"default"`)

When a session goes idle for `session_timeout`, `driftingd` checkpoints and uploads an immutable `trace.db`. Returning later on the same `session_id` automatically opens a fresh `run_id` linked via `parent_run_id`.

## Dual-Format S3 Lifecycle

1. **While active:** Litestream replicates WAL frames to `s3://<bucket>/<prefix>/<session_id>/<run_id>/live/trace.db` (~1s latency). `drifting tail --bucket ...` restores continuously via Litestream `Follow` mode.
2. **On finish / timeout:** `driftingd` runs a final Litestream sync, closes the replica, checkpoints SQLite (`PRAGMA wal_checkpoint(TRUNCATE)`), and uploads plain `trace.db` + `meta.json` to `s3://<bucket>/<prefix>/<session_id>/<run_id>/`. Finished runs are plain S3 objects readable by `sqlite3`, DuckDB (`<session_id>/*/trace.db`), or `curl` without Litestream.

## Configuration (`~/.drifting/config.yaml`)

```yaml
storage:
  type: s3
  bucket: my-drifting-bucket
  region: us-east-1
  prefix: sessions
  # endpoint: https://<account>.r2.cloudflarestorage.com  # optional for R2/MinIO
session_timeout: 2m
```

Environment variable overrides: `DRIFTING_S3_BUCKET`, `DRIFTING_S3_REGION`, `DRIFTING_S3_PREFIX`, `DRIFTING_S3_ENDPOINT`, `DRIFTING_OTLP_ADDR`, `DRIFTING_SESSION_TIMEOUT`.
