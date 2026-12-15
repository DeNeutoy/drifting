# Examples

All examples use **standard `opentelemetry-sdk`** with zero custom `drifting` SDK imports, and use PEP 723 inline dependencies so `uv run` handles everything automatically.

## 1. Single Coding-Agent Trace (`agent_demo.py`)

Simulates one agent debugging a failing test, emitting nested spans + correlated logs:

**Option A — Zero-daemon one-liner (`drifting run`):**
```bash
# Automatically injects OTLP env vars, captures stdout/stderr, git diff, and CPU/RSS
./bin/drifting run --session fix-auth-bug -- uv run examples/agent_demo.py --session fix-auth-bug

# Inspect the recorded run in your terminal (by session or explicit run ID)
./bin/drifting show --session fix-auth-bug

# View the captured git diff, list all runs, or export to Perfetto (https://ui.perfetto.dev)
./bin/drifting show --session fix-auth-bug --artifact git.diff.end
./bin/drifting ls
./bin/drifting export <run_id> -o trace.json
```

**Option B — Long-lived daemon + live `drifting tail`:**
```bash
# Terminal 1: start daemon
./bin/drifting daemon --session-timeout 15s

# Terminal 2: watch live
./bin/drifting tail --session fix-auth-bug

# Terminal 3: run agent
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --session fix-auth-bug
```

---

## 2. Multi-Task Agent Eval Suite + Cross-Session DuckDB Analytics (`eval_suite.py` + `query_duckdb.py`)

Runs 4 coding tasks across 2 models (`claude-sonnet` vs `gpt-4o-mini`) using pure standard OTLP, letting you compare `drifting run` vs `drifting daemon` directly, then query results with DuckDB's `sqlite_scanner` (zero ETL, local or S3).

**Option A — Wrapped as one self-contained run (`drifting run`):**
Captures all 8 eval traces in a single `trace.db` alongside stdout/stderr, exit code, CPU/RSS, and git diffs — finalizing and uploading to S3 immediately on exit:
```bash
./bin/drifting run --session eval-suite -- uv run examples/eval_suite.py
./bin/drifting show --session eval-suite
uv run examples/query_duckdb.py --session eval-suite
```

**Option B — Pure OTLP daemon (`drifting daemon`):**
Routes each `(task, model)` into 8 separate `trace.db` runs grouped into 4 `eval-<task>` sessions, finalizing automatically after `--session-timeout`:
```bash
# Terminal 1: start daemon (local-only, or set DRIFTING_S3_BUCKET to stream to S3)
./bin/drifting daemon --session-timeout 10s

# Terminal 2 (optional): live-tail all eval runs as they execute
./bin/drifting tail

# Terminal 3: run the 8-run eval benchmark
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/eval_suite.py

# Query across all runs with DuckDB (model scorecard, task matrix, tool p50/p95, correlated error logs)
uv run examples/query_duckdb.py

# Or query finalized trace.db files directly from your S3 bucket:
uv run examples/query_duckdb.py --s3 s3://my-drifting-bucket/sessions

# Or run any ad-hoc SQL query over `all_spans`, `all_logs`, and `all_runs`:
uv run examples/query_duckdb.py --sql "
  SELECT session_id, COUNT(DISTINCT run_id) AS runs, COUNT(*) AS spans
  FROM all_spans
  GROUP BY 1
  ORDER BY 1
"
```
