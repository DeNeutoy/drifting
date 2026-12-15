# Quickstart

Drifting supports two recording modes depending on your workflow: **command wrapping** (`drifting run`) and **always-on ingestion** (`drifting daemon`). Both produce identical `trace.db` files and stream to S3 automatically when configured.

---

## Mode 1: Wrap any command (`drifting run`)

No background daemon needed. `drifting run` spins up an ephemeral in-process OTLP listener, injects `OTEL_EXPORTER_OTLP_*` environment variables, tees `stdout`/`stderr`, records CPU/RSS + start/end git diffs, and flushes cleanly when the command exits.

```bash
# Wrap any command or OTel-instrumented agent
drifting run --thread fix-auth-bug -- uv run examples/agent_demo.py --thread fix-auth-bug
```

Inspect the recorded run directly in your terminal:

```bash
# Show run metadata, span tree, chronological logs, process stats, and artifacts
drifting show --thread fix-auth-bug

# Print the captured ending git diff
drifting show --thread fix-auth-bug --artifact git.diff.end

# List recorded runs (with status, duration, lineage, size, and remote bucket)
drifting ls

# Export to Chrome Trace / Perfetto JSON (load at https://ui.perfetto.dev)
drifting export <run_id> -o trace.json
```

!!! tip "Inspecting runs from S3"
    `drifting show` and `drifting export` accept local `.db` paths and `s3://...` URIs directly (even while a run is still live):

    ```bash
    drifting show s3://my-drifting-bucket/sessions/fix-auth-bug/<run_id>/trace.db
    drifting export s3://my-drifting-bucket/sessions/fix-auth-bug/<run_id>/trace.db -o trace.json
    ```

---

## Mode 2: Always-on daemon (`drifting daemon`)

For long-lived apps, multiple services, or live-tailing across threads, run the pure-OTLP daemon on `:4318`:

```bash
# Terminal 1 — start the OTLP + Litestream daemon
drifting daemon --session-timeout 15s

# Terminal 2 — live-tail spans and logs as they arrive
drifting tail --thread fix-auth-bug

# Terminal 3 — point any standard OTel app at :4318
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --thread fix-auth-bug
```

---

## Streaming to S3 (or R2 / MinIO)

By default, Drifting runs local-only (`~/.drifting/sessions/`). To enable live S3 streaming and finalized uploads for both `drifting run` and `drifting daemon`, run the interactive setup wizard:

```bash
drifting configure
```

Or configure non-interactively:

```bash
drifting configure --bucket my-drifting-bucket --region us-east-1 --prefix sessions
```

Check your effective configuration at any time:

```bash
drifting configure show
```

Standard AWS SDK credentials (`~/.aws`, `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`, IAM roles, or SSO) are loaded automatically. You can also override settings via environment variables:

```bash
export DRIFTING_S3_BUCKET=my-drifting-bucket
export DRIFTING_S3_REGION=us-east-1
export DRIFTING_S3_PREFIX=sessions
# export DRIFTING_S3_ENDPOINT=https://<account>.r2.cloudflarestorage.com
# export DRIFTING_SESSION_TIMEOUT=2m
```

Then list or tail runs from another machine:

```bash
drifting ls --remote --bucket my-drifting-bucket --prefix sessions
drifting tail --bucket my-drifting-bucket --prefix sessions
drifting tail --bucket my-drifting-bucket --prefix sessions --thread fix-auth-bug
```
