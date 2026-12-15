# Examples

All examples use **standard `opentelemetry-sdk`** with zero custom `drifting` SDK imports, and use PEP 723 inline dependencies so `uv run` handles everything automatically.

## 1. Single Coding-Agent Trace (`agent_demo.py`)

Simulates one agent debugging a failing test, emitting nested spans + correlated logs:

**Option A — Zero-daemon one-liner (`drifting run`):**
```bash
# Automatically injects OTLP env vars, captures stdout/stderr, git diff, and CPU/RSS
./bin/drifting run --thread fix-auth-bug -- uv run examples/agent_demo.py --thread fix-auth-bug

# Inspect the recorded run in your terminal (by thread or explicit run ID)
./bin/drifting show --thread fix-auth-bug

# View the captured git diff, list all runs, or export to Perfetto (https://ui.perfetto.dev)
./bin/drifting show --thread fix-auth-bug --artifact git.diff.end
./bin/drifting ls
./bin/drifting export <run_id> -o trace.json
```

**Option B — Long-lived daemon + live `drifting tail`:**
```bash
# Terminal 1: start daemon
./bin/drifting daemon --session-timeout 15s

# Terminal 2: watch live
./bin/drifting tail --thread fix-auth-bug

# Terminal 3: run agent
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --thread fix-auth-bug
```

---

## 2. Multi-Task Agent Eval Suite + Cross-Session DuckDB Analytics (`eval_suite.py` + `query_duckdb.py`)

Runs 4 coding tasks across 2 models (`claude-sonnet` vs `gpt-4o-mini` — 8 separate `trace.db` runs grouped into 4 `eval-<task>` threads), then queries across **all runs simultaneously** using DuckDB's `sqlite_scanner` (zero ETL, works both locally and from S3).

```bash
# Terminal 1: start daemon (local-only, or set DRIFTING_S3_BUCKET to stream to S3)
./bin/drifting daemon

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
  SELECT thread_id, COUNT(DISTINCT run_id) AS runs, COUNT(*) AS spans
  FROM all_spans
  GROUP BY 1
  ORDER BY 1
"
```
