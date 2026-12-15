# Examples

All examples in `examples/` use **standard `opentelemetry-sdk`** with zero custom `drifting` SDK imports and PEP 723 inline dependencies, so `uv run` handles everything automatically.

---

## 1. Single Coding-Agent Trace (`agent_demo.py`)

Simulates a coding agent debugging a failing test, emitting nested spans (`agent.task`, `llm.completion`, `tool.read_file`, `tool.bash`, `tool.edit_file`) and span-correlated logs.

=== "Zero-daemon (`drifting run`)"

    ```bash
    # Automatically injects OTLP env vars, captures stdout/stderr, git diff, and CPU/RSS
    drifting run --session fix-auth-bug -- uv run examples/agent_demo.py --session fix-auth-bug

    # Inspect the recorded run in your terminal
    drifting show --session fix-auth-bug

    # View the captured git diff, list runs, or export to Perfetto
    drifting show --session fix-auth-bug --artifact git.diff.end
    drifting ls
    drifting export <run_id> -o trace.json
    ```

=== "Long-lived daemon (`drifting daemon`)"

    ```bash
    # Terminal 1: start daemon
    drifting daemon --session-timeout 15s

    # Terminal 2: live-tail incoming spans and logs
    drifting tail --session fix-auth-bug

    # Terminal 3: run the agent
    OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --session fix-auth-bug
    ```

---

## 2. Multi-Task Agent Eval Suite + DuckDB Analytics (`eval_suite.py` + `query_duckdb.py`)

Runs 4 coding tasks across 2 models (`claude-sonnet` vs `gpt-4o-mini`) using pure standard OTLP, letting you compare `drifting run` vs `drifting daemon` side by side, then analyze all runs together with DuckDB's `sqlite_scanner`.

=== "Wrapped single run (`drifting run`)"

    Captures all 8 eval traces in one self-contained `trace.db` alongside `stdout`/`stderr`, exit code, CPU/RSS, and git diffs — finalizing and uploading to S3 immediately on exit:

    ```bash
    drifting run --session eval-suite -- uv run examples/eval_suite.py
    drifting show --session eval-suite
    uv run examples/query_duckdb.py --session eval-suite
    ```

=== "Pure OTLP daemon (`drifting daemon`)"

    Routes each `(task, model)` into 8 separate `trace.db` runs grouped into 4 `eval-<task>` sessions, finalizing automatically after `--session-timeout`:

    ```bash
    # Terminal 1: start daemon
    drifting daemon --session-timeout 10s

    # Terminal 2 (optional): live-tail all eval runs
    drifting tail

    # Terminal 3: run the 8-run eval benchmark
    OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/eval_suite.py

    # Query across all runs (model scorecard, task matrix, tool p50/p95, correlated error logs)
    uv run examples/query_duckdb.py

    # Or query finalized trace.db files directly from S3:
    uv run examples/query_duckdb.py --s3 s3://my-drifting-bucket/sessions
    ```
