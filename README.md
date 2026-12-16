# Drifting

**Drifting is a serverless, streaming flight recorder for agent traces.**

Drifting combines:
- standard OpenTelemetry (OTLP/HTTP) traces and logs
- wrapped command stdout/stderr
- git diffs and process stats

into self-contained SQLite files that stream live to S3 via [Litestream](https://litestream.io/) (~1s latency) and compact into plain, standalone `.db` objects when a run finishes.

This allows you to:
- live-tail traces and logs as they arrive, with no SDK or server required
- query completed runs directly with `sqlite3`, DuckDB, or export to view in [Perfetto](https://ui.perfetto.dev)
- share single single files with encapsulated context and sub-agent lineage
- Inspect artifacts from completed runs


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
Bounded job / CI / Sandbox                  Operator / Viewer
  drifting run -- <cmd>                     ┌─────────────────────────────┐
   ├─ ephemeral OTLP (:0) + env injection   │ drifting tail / ls / export │
   ├─ stdout/stderr tee + CPU/RSS stats     │  ├─ live: Litestream Follow │
   └─ git branch/SHA + start/end diffs      │  └─ done: plain .db GET     │
                    │                       └──────────────┬──────────────┘
Sidecar / Multi-app │                                      │
  drifting daemon (:4318)                                  ▼
   └─ OTLP traces + logs ──► local SQLite (WAL) ──► S3 / R2 / GCS
                               WAL frames / .db     <prefix>/<session>/<run>/
                                                      ├─ live/trace.db
                                                      ├─ trace.db (final)
                                                      └─ meta.json
```

- **Zero custom SDK:** Drifting captures OpenTelemetry traces and logs out of the box, with no custom SDK. Just point any OTel app at `:4318` and start tracing.
- **2 modes:** `drifting run` for wrapping any command or OTel-instrumented agent, and `drifting daemon` for long-lived applications or CI/sandbox environments.
- **Self-contained `drifting run`:** Spins up an ephemeral in-process OTLP endpoint, tees stdout/stderr, captures exit code + git diffs + RSS/CPU, streams live to S3, and flushes cleanly on exit - no background daemon needed for CI or sandboxes.
- **Crash-independent logging to S3:** While active, Litestream streams WAL frames (~1s live tailing). On finish, the WAL is checkpointed and uploaded as a single standalone `trace.db` readable directly by `sqlite3` or DuckDB directly.

---

## Quickstart

### Mode 1: Wrap any command (`drifting run`, zero daemon needed)

```bash
# Run any command or OTel-instrumented agent - OTLP env vars are injected automatically
./bin/drifting run --session fix-auth-bug -- uv run examples/agent_demo.py --session fix-auth-bug

# Inspect recorded runs (spans, logs, git metadata, diffs) or export to Perfetto
./bin/drifting show --session fix-auth-bug
./bin/drifting ls
./bin/drifting export <run_id> -o trace.json
```

### Mode 2: Long-lived daemon (`drifting daemon` + live `drifting tail`)

```bash
# Terminal 1 - start the drifting daemon (background OTel receiver)
./bin/drifting daemon --session-timeout 15s

# Terminal 2 (optional) - live-tail spans and logs as they arrive
./bin/drifting tail --session fix-auth-bug

# Terminal 3 - point any OTel app at the drifting daemon's :4318 endpoint
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --session fix-auth-bug
```

---

## Inspecting Runs (`drifting show`)

`drifting show` allows you to inspect any recorded run (local or remote) directly in your terminal - metadata, indented span tree, chronological logs and OpenTelemetry events, process RSS/CPU stats, child sub-agents, and captured git diffs. Works with run IDs, `--session`, local `.db` paths, or `s3://` URIs (even while a run is still live):

```bash
# Inspect the latest run in a session, or a specific run ID
drifting show --session fix-auth-bug
drifting show 20261215-073307-3f3a08

# Filter to spans, logs, or structured OTel events only
drifting show --session fix-auth-bug --only events

# Print a captured artifact (e.g. git diff) to stdout
drifting show --session fix-auth-bug --artifact git.diff.end

# Inspect directly from S3 (finalized trace.db or live Litestream replica)
drifting show s3://my-drifting-bucket/sessions/...
```

Example output:

```text
Run:      fix-auth-bug/20261215-073307-3f3a08
Status:   finished (exit=0)  duration=995ms
Started:  2026-12-14 23:33:07 PST
Command:  uv run examples/agent_demo.py --session fix-auth-bug
Git:      main @ 94557b53944a (dirty)
Process:  peak_rss=2.5MB  peak_cpu=0.0%  samples=1
Remote:   s3://my-drifting-bucket/sessions/fix-auth-bug/20261215-073307-3f3a08/trace.db

Spans (7):
  OK   agent.task                           502ms  repo=acme/api task.id=fix-auth-bug
    OK   llm.completion                        86ms  gen_ai.request.model=claude-sonnet gen_ai.usage.input_tokens=1240
    OK   tool.read_file                        35ms  file.path=auth/tokens.py lines=142
    ERR  tool.bash                             99ms  msg="exit code 1"  cmd=pytest tests/test_auth.py exit_code=1
    OK   llm.completion                        97ms  gen_ai.request.model=claude-sonnet gen_ai.usage.input_tokens=2380
    OK   tool.edit_file                        33ms  diff.lines=14 file.path=auth/tokens.py
    OK   tool.bash                             87ms  cmd=pytest tests/test_auth.py exit_code=0

Logs (8):
  23:33:08.243  EVT   [span=b45b62b4]  gen_ai.user.message  {"content":"Fix expired JWT refresh race condition"}
  23:33:08.378  EVT   [span=ac8424cb]  agent.plan  {"steps":["inspect auth/tokens.py","reproduce with pytest"]}
  23:33:08.514  ERROR [span=d221ca34]  FAILED tests/test_auth.py::test_concurrent_refresh - AssertionError: 401 != 200
  23:33:08.648  EVT   [span=08c1a184]  agent.file.edited  {"diff_lines":14,"path":"auth/tokens.py"}
  23:33:08.737  INFO  [span=5e3f0e40]  12 passed in 0.74s

Artifacts (1):
  git.diff.end          text/x-diff       1.2 KB
  (inspect with: drifting show 20261215-073307-3f3a08 --artifact <key>)
```

---

## Streaming to S3 (or R2 / MinIO)

By default, Drifting logs to a local SQLite file. However, the main purpose of Drifting is to stream traces to S3. To do this, you need to specify an S3 bucket and prefix.

Run `drifting configure` to write `~/.drifting/config.yaml` (standard AWS SDK credentials from `~/.aws` or environment variables are used automatically):

```bash
drifting configure
# or non-interactively:
drifting configure --bucket my-drifting-bucket --region us-east-1 --prefix sessions
```

Or configure via environment variables:

```bash
export DRIFTING_S3_BUCKET=my-drifting-bucket
export DRIFTING_S3_REGION=us-east-1
export DRIFTING_S3_PREFIX=sessions
# export DRIFTING_S3_ENDPOINT=http://localhost:9000
# export DRIFTING_SESSION_TIMEOUT=2m
```

Both `drifting run` and `drifting daemon` read this config automatically. The same quickstart example from above will now stream to S3, allowing you to tail the running process logs/ OTLP traces live from another machine:

```bash
# Run any command or OTel-instrumented agent - OTLP env vars are injected automatically
./bin/drifting run --session fix-auth-bug -- uv run examples/agent_demo.py

# Tail the running process logs/ OTLP traces live from another machine
./bin/drifting tail --bucket my-drifting-bucket --prefix sessions
```

---

## Sessions, Runs & Inactivity Timeout

Coding agents and interactive workflows don't map cleanly to a single process exit - you might pause a conversation and resume (or fork) it days later. Drifting separates logical **sessions** from immutable **runs**:

| Concept | Meaning | Storage path |
|---|---|---|
| **`session_id`** | Logical conversation or task | `~/.drifting/sessions/<session_id>/` |
| **`run_id`** | One execution / activity window; immutable once finished | `<session_id>/<run_id>/trace.db` |
| **`parent_run_id`** | Prior run in the session (or explicit fork target) | Recorded in `meta.json` & `session_info` |

**How `drifting daemon` picks the `session_id` for incoming OTLP requests:**
1. URL path: `http://127.0.0.1:4318/s/<session_id>/v1/{traces,logs}` (or `/r/<run_id>/v1/...` to pin a specific run)
2. HTTP header: `X-Drifting-Session` (or `X-Drifting-Run`)
3. OTel resource, span, or log attribute: `session.id` or `gen_ai.conversation.id`
4. Fallback: `service.name` (or `default`)

In daemon mode, traffic arriving within `--session-timeout` (default `2m`) appends to the active run; once idle past the window, the run finalizes and subsequent traffic starts a new `run_id` linked via `parent_run_id`. In `drifting run`, the run starts and finishes cleanly with the child process.

---

## CLI Reference

```bash
# Wrap a command to enable automatic OTLP tracing, stdout/stderr, git diffs, CPU/RSS, and S3 streaming
drifting run [--session ID] [--parent RUN_ID] [--prefix PFX] [--no-git] [--quiet] -- <cmd...>

# Start the long-lived OTLP + Litestream daemon
drifting daemon [--otlp-addr 127.0.0.1:4318] [--session-timeout 2m] [--config PATH] [--log PATH]

# Live-stream spans and logs (local or S3)
drifting tail [--dir DIR] [--bucket BKT --prefix PFX] [--session ID] [--run ID] [--only all|spans|logs|events]

# List runs with status, duration, lineage, size, and remote bucket (local or S3)
drifting ls [dir|s3://...] [--dir DIR] [--remote] [--session ID]

# Inspect a run in the terminal (by run ID, session, local .db path, or s3:// URI)
drifting show <run_id|session/run|path|s3://...> | --session ID [--only all|spans|logs|events] [--artifact KEY]

# Export a run to Chrome Trace / Perfetto JSON (load at https://ui.perfetto.dev)
drifting export <run_id|session/run|path|s3://...> [--format perfetto] [-o trace.json]

# Configure ~/.drifting/config.yaml interactively or inspect effective settings
drifting configure [--show] [--bucket BKT --region REG --prefix PFX] [--local]

# Check daemon status / version
drifting ping
drifting version
```

---

## Querying Traces Directly

Every finished run is a plain SQLite file with five tables (`session_info`, `spans`, `logs`, `process_events`, `artifacts`) aligned on Unix nanosecond timestamps:

```bash
# Inspect spans in one run with sqlite3
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT name, ROUND(duration_ns/1e6, 1) AS ms, status_code FROM spans ORDER BY start_time_ns;"

# View captured git diff artifact from a wrapped run
sqlite3 ~/.drifting/sessions/fix-auth-bug/<run_id>/trace.db \
  "SELECT CAST(data AS TEXT) FROM artifacts WHERE key = 'git.diff.end';"

# Query across many local or S3 runs with DuckDB
uv run examples/query_duckdb.py
uv run examples/query_duckdb.py --s3 s3://my-drifting-bucket/sessions
```

---

## Why not use an OpenTelemetry Collector?

Both listen on `:4318` and offload OTLP from your process, but they solve different problems: the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) is a **router to an observability backend**, whereas Drifting is a **self-contained flight recorder where S3 + SQLite *is* the backend**.

- **Query-ready artifacts** The OTel Collector's S3 exporter flushes time-bucketed JSON/protobuf blobs that require Athena/Glue/ETL to query. Drifting writes an indexed SQLite `.db` per run - immediately queryable with `sqlite3` or DuckDB, exportable to Perfetto, and portable enough to attach to a bug report or share in Slack.
- **Live streaming over S3 (drifting tail):** Drifting allows you to live-tail an agent running inside a locked-down container, CI runner, or sandbox using only an S3 bucket. This enables extreme portability to everywhere you want your agents to run (CI, Sandboxes, etc.)
- **Rich local context + session lifecycle:** `drifting run` correlates OTLP spans with raw stdout/stderr, exit codes, CPU/RSS samples, and start/end `git diff` patches in the same `.db`, organized into `session_id` → `run_id` → `parent_run_id` lineage.



## Further Reading

- [Documentation Site](https://deneutoy.github.io/drifting/)
- [Examples](examples/README.md) - single-agent demo, multi-task eval suite (`eval_suite.py`), and cross-session DuckDB analytics from local disk or S3 (`query_duckdb.py`)
- [Architecture](docs/architecture.md) - system diagram, S3 lifecycle, and configuration details
- [Changelog](CHANGELOG.md) - release history and notable changes
