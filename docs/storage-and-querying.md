# Storage, S3 Lifecycle & Querying

## Sessions, Runs & Inactivity Timeout

Coding agents and interactive workflows rarely map to a single process exit - you might pause a conversation and resume (or fork) it days later. Drifting separates logical **sessions** from immutable **runs**:

| Concept | Meaning | Storage path |
|---|---|---|
| **`session_id`** | Logical conversation or task | `~/.drifting/sessions/<session_id>/` |
| **`run_id`** | One execution / activity window; immutable once finished | `<session_id>/<run_id>/trace.db` |
| **`parent_run_id`** | Prior run in the session (or explicit fork target) | Recorded in `meta.json` & `session_info` |

**How `drifting daemon` routes incoming OTLP requests to a `session_id`:**

1. URL path: `http://127.0.0.1:4318/s/<session_id>/v1/{traces,logs}` (or `/r/<run_id>/v1/...` to pin a specific run)
2. HTTP header: `X-Drifting-Session` (or `X-Drifting-Run`)
3. OTel resource, span, or log attribute: `session.id` or `gen_ai.conversation.id`
4. Fallback: `service.name` (or `default`)

In daemon mode, traffic arriving within `--session-timeout` (default `2m`) appends to the active run; once idle past the window, the run finalizes and subsequent traffic opens a new `run_id` linked via `parent_run_id` (`relation=continuation`). In `drifting run`, each run gets its own isolated `trace.db` (guarded by an exclusive `.lock` `flock`) and injects `DRIFTING_CONTEXT=session=<id>,run=<id>,depth=<n>` so nested or parallel sub-agent `drifting run` processes automatically link as `relation=subagent` (capturing W3C `TRACEPARENT` when present) without ever colliding on SQLite or Litestream. Top-level continuations skip `subagent` runs when resolving `parent_run_id`.

---

## Dual-Format S3 Lifecycle

When an S3 bucket is configured (`drifting configure` or `DRIFTING_S3_BUCKET`):

1. **While active:** Litestream streams SQLite WAL frames to `s3://<bucket>/<prefix>/<session_id>/<run_id>/live/trace.db` (~1s latency). `drifting tail --bucket ...` follows live updates continuously, and `drifting show s3://...` automatically falls back to a one-shot Litestream restore if the run hasn't finalized yet.
2. **On finish / timeout:** Drifting runs a final Litestream sync, closes the replica, checkpoints SQLite (`PRAGMA wal_checkpoint(TRUNCATE)`), and uploads plain standalone `trace.db` + `meta.json` to `s3://<bucket>/<prefix>/<session_id>/<run_id>/`.

Finished runs are ordinary S3 objects readable by `sqlite3`, DuckDB, `drifting show`, or `curl` with zero Litestream dependency.

---

## SQLite Schema

Every `trace.db` has five tables aligned on Unix nanosecond timestamps:

| Table | Purpose | Key columns |
|---|---|---|
| `session_info` | Key-value run metadata | `key`, `value` (`session_id`, `run_id`, `parent_run_id`, `status`, `exit_code`, `command`, `git_branch`, `git_sha`, `s3_bucket`, `s3_prefix`, ...) |
| `spans` | OpenTelemetry spans | `trace_id`, `span_id`, `parent_span_id`, `name`, `start_time_ns`, `end_time_ns`, `duration_ns`, `status_code`, `attributes`, `events` |
| `logs` | OTLP logs, OTel log-based events & `stdout`/`stderr` | `timestamp_ns`, `source`, `event_name`, `severity`, `body`, `trace_id`, `span_id`, `attributes` |
| `process_events` | Process lifecycle & CPU/RSS samples | `timestamp_ns`, `kind` (`process.start`, `process.stats`, `process.exit`), `data` (JSON) |
| `artifacts` | Attached diffs / blobs | `timestamp_ns`, `span_id`, `key` (`git.diff.start`, `git.diff.end`), `media_type`, `data` |

---

## Querying Directly

### With `sqlite3`

```bash
# Inspect spans in one run
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT name, ROUND(duration_ns/1e6, 1) AS ms, status_code FROM spans ORDER BY start_time_ns;"

# View captured ending git diff
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT CAST(data AS TEXT) FROM artifacts WHERE key = 'git.diff.end';"
```

### Across many runs with DuckDB

Use `examples/query_duckdb.py` to query across all local or S3 `trace.db` files simultaneously with DuckDB's `sqlite_scan()` (zero ETL):

```bash
# Local runs
uv run examples/query_duckdb.py

# Finalized runs synced from S3
uv run examples/query_duckdb.py --s3 s3://my-drifting-bucket/sessions

# Ad-hoc SQL across unified views (all_spans, all_logs, all_runs)
uv run examples/query_duckdb.py --sql "
  SELECT session_id, COUNT(DISTINCT run_id) AS runs, COUNT(*) AS spans
  FROM all_spans
  GROUP BY 1
  ORDER BY 1
"
```

### Timeline visualization with Perfetto

```bash
drifting export <run_id> -o trace.json
# Or directly from S3:
drifting export s3://my-drifting-bucket/sessions/fix-auth-bug/<run_id>/trace.db -o trace.json
```

Open `trace.json` at [ui.perfetto.dev](https://ui.perfetto.dev) to inspect the span waterfall and span-correlated logs.
