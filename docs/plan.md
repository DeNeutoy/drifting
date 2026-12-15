# Drifting — Trace & Log Streaming Prototype Plan

A local-first, S3-streamed trace and log recorder built around a single core primitive: **OTLP → local SQLite (WAL) → Litestream live S3 replication → compacted standalone `.db` on finish**.

A lightweight background daemon (`driftingd`) accepts standard OpenTelemetry traces and logs over HTTP, organizes executions into **threads (`thread_id`)** and **immutable runs (`run_id`)** separated by a configurable browser-style inactivity window (`--session-timeout`), and streams WAL frames to S3 in real time (~1s latency). A small CLI (`drifting`) syncs from S3 (or reads locally) to live-tail spans and logs in the terminal, list runs, and export traces to Perfetto/Chrome Trace JSON.

---

## Goals & Scope

**v1 Goals (Implemented)**
- **Zero custom SDK required:** Any app/agent using standard OpenTelemetry (Python, TS, Go, Rust, LangGraph, PydanticAI, etc.) works out of the box via `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318`.
- **Thread / Run model with configurable session timeout:** Logical conversations (`thread_id`, extracted from `gen_ai.conversation.id` / `session.id` / `thread.id` / `X-Drifting-Thread` / `service.name`) map to folders `<thread_id>/<run_id>/trace.db`. Inactivity past `--session-timeout` finalizes the current run cleanly; returning later on the same thread starts a new run linked via `parent_run_id` (naturally supporting multi-day resume and forking without mutating old `.db` files).
- **Unified OTLP traces + logs in one SQLite file:** Spans and log records land in the same `trace.db` aligned on Unix nanosecond timestamps and `trace_id`/`span_id`.
- **Crash-independent & live-streamable:** Even if a sandbox/container OOMs or gets SIGKILLed mid-run, every committed span and log record is already replicated to S3 via Litestream.
- **Dual-format S3 lifecycle:** Active runs stream WAL frames via Litestream (~1s latency); finished runs are checkpointed and uploaded as a single plain compacted `trace.db` object directly readable by `sqlite3`, DuckDB, or `curl` without Litestream.
- **Schema-agnostic replication core:** `driftingd`'s Unix socket + Litestream layer stays generic so any local SQLite database can still register and stream to S3.
- **Terminal-first verification:** Live-tail spans and logs in the terminal (`drifting tail`), list runs (`drifting ls`), and export Perfetto JSON (`drifting export`).

**v2 Implemented**
- `drifting run -- <cmd>` (self-contained subprocess wrapper with ephemeral OTLP server, stdout/stderr tee, exit code capture, PID/CPU/RSS sampling in `process_events`, and start/end `git diff` capture in `artifacts`).

**Future Roadmap**
- Live filesystem mutation correlation (`fsnotify`) inside `drifting run`.
- Web UI (`drifting serve` + Preact trace waterfall, correlated log viewer, diff viewer).

---

## User-Facing Workflow (v1)

```bash
# Terminal 1: start the daemon (configurable browser-style inactivity window)
./bin/drifting daemon --session-timeout 2m

# Terminal 2: live-tail incoming spans & logs (from S3 or local dir)
./bin/drifting tail --bucket my-bucket --prefix sessions
# or locally without S3:
./bin/drifting tail --thread fix-auth-bug

# Terminal 3: run any OTel-instrumented script / agent
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --thread fix-auth-bug

# Explicit run bracketing / forking (optional)
RUN_ID=$(./bin/drifting start --thread fix-auth-bug --parent <prev_run_id>)
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318/s/$RUN_ID uv run examples/agent_demo.py
./bin/drifting finish "$RUN_ID"

# Inspect & export afterwards
./bin/drifting ls
./bin/drifting export <run_id> --format perfetto -o trace.json
```

---

## Storage Layout

```text
Local:  ~/.drifting/sessions/<thread_id>/<run_id>/
          ├─ trace.db    (SQLite WAL while active, checkpointed on finish)
          ├─ meta.json   (thread_id, run_id, parent_run_id, status, timestamps)
          └─ .done       (sentinel written on finish)

S3:     s3://<bucket>/<prefix>/<thread_id>/<run_id>/
          ├─ live/trace.db  (Litestream WAL frames while active)
          ├─ trace.db       (plain compacted SQLite uploaded on finish)
          └─ meta.json
```
