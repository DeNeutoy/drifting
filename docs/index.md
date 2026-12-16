# Drifting
**Drifting is a serverless, streaming flight recorder for agent traces.**

Drifting combines:
- standard OpenTelemetry (OTLP/HTTP) traces and logs
- wrapped command `stdout`/`stderr`
- git diffs
- process stats
into self-contained SQLite files that stream live to S3 via [Litestream](https://litestream.io/) (~1s latency) and compact into plain, standalone `.db` objects when a run finishes.

This allows you to:
- live-tail traces and logs as they arrive, with no SDK or server required
- query completed runs directly with `sqlite3`, DuckDB, or export to view in [Perfetto](https://ui.perfetto.dev)
- share single single files with encapsulated context and sub-agent lineage
- Inspect artifacts from completed runs

---

## Install

=== "curl (macOS / Linux)"

    ```bash
    curl -fsSL https://raw.githubusercontent.com/DeNeutoy/drifting/main/install.sh | sh
    ```

=== "Go"

    ```bash
    go install github.com/DeNeutoy/drifting/cmd/drifting@latest
    ```

=== "From source"

    ```bash
    git clone https://github.com/DeNeutoy/drifting.git
    cd drifting
    make build   # produces ./bin/drifting
    ```

---

## How it works

```mermaid
flowchart LR
  subgraph Producer
    R["drifting run -- &lt;cmd&gt;<br/>ephemeral OTLP (:0)<br/>stdout/stderr, git diff, RSS/CPU"]
    D["drifting daemon (:4318)<br/>always-on OTLP/HTTP"]
    DB[("Local SQLite (WAL)<br/>trace.db")]
    R --> DB
    D --> DB
  end

  subgraph S3["S3 / R2 / MinIO"]
    LIVE["live/trace.db<br/>Litestream WAL (~1s)"]
    FINAL["trace.db + meta.json<br/>standalone compacted .db"]
  end

  subgraph Viewer["Operator / Analytics"]
    CLI["drifting show / tail / export"]
    SQL["sqlite3 · DuckDB · Perfetto"]
  end

  DB -->|"live stream"| LIVE
  DB -->|"checkpoint on finish"| FINAL
  LIVE --> CLI
  FINAL --> CLI
  FINAL --> SQL
```

- **2 modes:** `drifting run` for wrapping any command or OTel-instrumented agent, and `drifting daemon` for long-lived applications or CI/sandbox environments.
- **Crash-independent logging to S3:** While active, Litestream streams WAL frames (~1s live tailing). On finish, the WAL is checkpointed and uploaded as a single standalone `trace.db` readable directly by `sqlite3` or DuckDB directly.

---

## Why not use an OpenTelemetry Collector?

Both listen on `:4318` and offload OTLP from your process, but the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) is a **router to an observability backend**, whereas Drifting is a **self-contained flight recorder where S3 + SQLite *is* the backend**. This allows you to:

- **Query-ready artifacts:** Every finished run is an indexed SQLite `.db` immediately queryable with `sqlite3`, DuckDB, or `drifting show`, exportable to Perfetto, and portable enough to share directly via an `s3://` link.
- **Live streaming over S3 (~1s):** Drifting allows you to live-tail an agent running inside a locked-down container, CI runner, or sandbox using only an S3 bucket. This enables extreme portability to everywhere you want your agents to run (CI, Sandboxes, etc.)
- **Correlated local context:** `drifting run` captures raw `stdout`/`stderr`, exit codes, CPU/RSS samples, and start/end `git diff` patches alongside OTLP spans in the same `.db`, organized into `session_id` → `run_id` → `parent_run_id` lineage.

---

## Next steps

- [Quickstart](quickstart.md) - run your first trace in under a minute
- [CLI Reference](cli.md) - full command & flag documentation
- [Storage & Querying](storage-and-querying.md) - schema, S3 lifecycle, DuckDB, and Perfetto
- [Examples](examples.md) - coding agent demo, multi-model eval suite, and DuckDB analytics
