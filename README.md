# Drifting

**Local-first, S3-streamed flight recorder for OpenTelemetry traces and logs.**

Drifting turns standard OpenTelemetry (OTLP/HTTP) traces and logs into self-contained SQLite files that stream live to S3 via [Litestream](https://litestream.io/) (~1s latency) and compact into plain, standalone `.db` objects when a run finishes.

No Postgres, ClickHouse, Kafka, ingest server, or custom SDK required—point any OpenTelemetry-instrumented app or AI agent at `http://127.0.0.1:4318`, watch live from S3 in your terminal, and query completed runs directly with `sqlite3`, DuckDB, or [Perfetto](https://ui.perfetto.dev).

---

## Install

**macOS / Linux (curl):**
```bash
curl -fsSL https://raw.githubusercontent.com/DeNeutoy/drifting/main/install.sh | sh
```

**With Go:**
```bash
go install github.com/DeNeutoy/drifting/cmd/drifting@latest
```

**From source:**
```bash
git clone https://github.com/DeNeutoy/drifting.git
cd drifting
make build   # produces ./bin/drifting
```

---

## How it works

```
Any OTel App / Agent                        Operator / Viewer
┌───────────────────────────┐               ┌─────────────────────────────┐
│ OTel SDK (Python/TS/Go…)  │               │ drifting tail / ls / export │
│         │ OTLP/HTTP       │               │  ├─ live: Litestream Follow │
│         ▼                 │               │  └─ done: plain .db GET     │
│ drifting daemon (:4318)   │               └──────────────┬──────────────┘
│  ├─ OTLP traces + logs    │                              │
│  ├─ local SQLite (WAL) ───┼── WAL frames / final .db ───►│ S3 / R2 / GCS
│  └─ Litestream replicator │                              │ <prefix>/<thread>/<run>/
└───────────────────────────┘                              │   ├─ live/trace.db
                                                           │   ├─ trace.db (final)
                                                           │   └─ meta.json
```

- **Single static binary:** Pure Go + pure-Go SQLite (`modernc.org/sqlite`), no CGO or external runtime dependencies.
- **Zero custom SDK:** Works with standard `OTEL_EXPORTER_OTLP_ENDPOINT` (Protobuf or JSON, with gzip) on `/v1/traces` and `/v1/logs`.
- **Crash-independent:** Writes hit local SQLite WAL first and replicate continuously in the background. If a sandbox/container OOMs or gets killed, committed spans and logs are already in S3.
- **Dual-format S3 lifecycle:** While active, Litestream streams WAL frames for ~1s live tailing. Once idle/finished, the daemon checkpoints the WAL and uploads a single compacted `trace.db` readable directly by `sqlite3` or DuckDB without Litestream.

---

## Quickstart (Local)

Run in three terminals (uses `uv` for the Python demo script):

```bash
# Terminal 1 — start the daemon (local-only until S3 is configured)
drifting daemon --session-timeout 15s

# Terminal 2 — live-tail spans and logs as they arrive
drifting tail --thread fix-auth-bug

# Terminal 3 — run the simulated coding agent (uses standard opentelemetry-sdk)
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --thread fix-auth-bug
```

Wait 15 seconds (or run `drifting run finish fix-auth-bug`) and run the demo a second time to see automatic session rollover linked via `PARENT`:

```bash
drifting ls
```

```text
THREAD        RUN_ID                  STATUS    SPANS  ERRORS  LOGS  DURATION  PARENT                  STARTED
fix-auth-bug  20261214-083058-cbf1e2  active    7      1       8     1s*       20261214-083055-a2b8b8  2026-12-14 00:30:58
fix-auth-bug  20261214-083055-a2b8b8  finished  7      1       8     2.757s    -                       2026-12-14 00:30:55
```

---

## Streaming to S3 (or R2 / MinIO)

Create `~/.drifting/config.yaml` (standard AWS SDK credentials from `~/.aws` or environment variables are used automatically):

```yaml
storage:
  type: s3
  bucket: my-drifting-bucket
  region: us-east-1
  prefix: sessions
  # endpoint: https://<account>.r2.cloudflarestorage.com  # optional for R2 / MinIO
session_timeout: 2m
```

Or configure via environment variables:

```bash
export DRIFTING_S3_BUCKET=my-drifting-bucket
export DRIFTING_S3_REGION=us-east-1
export DRIFTING_S3_PREFIX=sessions
# export DRIFTING_S3_ENDPOINT=http://localhost:9000
# export DRIFTING_SESSION_TIMEOUT=2m
```

Then tail live from another machine:

```bash
drifting tail --bucket my-drifting-bucket --prefix sessions
# Filter to one thread:
drifting tail --bucket my-drifting-bucket --prefix sessions --thread fix-auth-bug
```

---

## Threads, Runs & Session Timeout

Coding agents and interactive workflows don't map cleanly to a single process exit—you might pause a conversation and resume (or fork) it days later. Drifting uses a browser-style inactivity window (`--session-timeout`, default `2m`):

| Concept | Meaning | Storage path |
|---|---|---|
| **`thread_id`** | Logical conversation or task | `~/.drifting/sessions/<thread_id>/` |
| **`run_id`** | One continuous activity window; immutable once finished | `<thread_id>/<run_id>/trace.db` |
| **`parent_run_id`** | Prior run in the thread (or explicit fork target) | Recorded in `meta.json` & `session_info` |

**How `drifting daemon` picks the `thread_id` for incoming OTLP requests:**
1. URL path: `http://127.0.0.1:4318/t/<thread_id>/v1/{traces,logs}` (or `/s/<run_id>/v1/...` to pin a specific run)
2. HTTP header: `X-Drifting-Thread` (or `X-Drifting-Run`)
3. OTel resource, span, or log attribute: `gen_ai.conversation.id`, `session.id`, or `thread.id`
4. Fallback: `service.name` (or `default`)

While traffic arrives within `session_timeout`, spans and logs append to the active run. Once idle past the timeout, `drifting daemon` checkpoints and uploads an immutable `trace.db`. Returning later on the same `thread_id` starts a fresh `run_id` automatically linked to the previous one via `parent_run_id`.

---

## CLI Reference

```bash
# Start the background OTLP + Litestream daemon
drifting daemon [--otlp-addr 127.0.0.1:4318] [--session-timeout 2m] [--config PATH] [--log PATH]

# Live-stream spans and logs (local or S3)
drifting tail [--dir DIR] [--bucket BKT --prefix PFX] [--thread ID] [--run ID] [--only all|spans|logs]

# List runs with counts and lineage
drifting ls [--dir DIR] [--thread ID]

# Export a run to Chrome Trace / Perfetto JSON (load at https://ui.perfetto.dev)
drifting export <run_id|thread/run|path> [--format perfetto] [-o trace.json]

# Explicitly start/fork or finish a run
drifting run start  [--thread ID] [--parent RUN_ID] [--name NAME] [--prefix PFX]
drifting run finish <run_id|thread_id>

# Check daemon status / version
drifting ping
drifting version
```

---

## Querying Traces Directly

Every finished run is a plain SQLite file with three tables (`session_info`, `spans`, `logs`) aligned on Unix nanosecond timestamps:

```bash
# Inspect spans in one run with sqlite3
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT name, ROUND(duration_ns/1e6, 1) AS ms, status_code FROM spans ORDER BY start_time_ns;"

# Find logs emitted during failed spans
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT s.name, l.severity, l.body FROM logs l JOIN spans s ON l.span_id = s.span_id WHERE s.status_code = 2;"

# Export waterfall + logs to Perfetto
drifting export <run_id> -o trace.json
```

---

## Releasing

Pushing a semver tag triggers `.github/workflows/release.yml` (GoReleaser), which tests, cross-compiles `darwin`/`linux` (`amd64`/`arm64`) tarballs + `checksums.txt`, and publishes a GitHub Release picked up automatically by `install.sh`:

```bash
git tag v0.1.0
git push origin v0.1.0
```

---

## Further Reading

- [Examples](examples/README.md) — single-agent demo, multi-task eval suite (`eval_suite.py`), and cross-session DuckDB analytics from local disk or S3 (`query_duckdb.py`)
- [Architecture](docs/architecture.md) — system diagram, S3 lifecycle, and configuration details
- [Plan & Roadmap](docs/plan.md) — v1 scope and v2 roadmap (`drifting wrap` subprocess/git capture, web trace viewer)
