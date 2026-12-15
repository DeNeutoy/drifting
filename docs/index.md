# Drifting

**Local-first, S3-streamed flight recorder for OpenTelemetry traces, logs, and command runs.**

Drifting turns standard OpenTelemetry (OTLP/HTTP) traces and logs—plus wrapped command `stdout`/`stderr`, git diffs, and process stats—into self-contained SQLite files that stream live to S3 via [Litestream](https://litestream.io/) (~1s latency) and compact into plain, standalone `.db` objects when a run finishes.

No Postgres, ClickHouse, Kafka, ingest server, or custom SDK required. Wrap any command with `drifting run -- <cmd>` (or run `drifting daemon` on `:4318`), watch live from S3 in your terminal, and inspect or query runs directly with `drifting show`, `sqlite3`, DuckDB, or [Perfetto](https://ui.perfetto.dev).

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

- **Single static binary:** Pure Go + pure-Go SQLite (`modernc.org/sqlite`), no CGO or external runtime dependencies.
- **Zero custom SDK:** Works with standard `OTEL_EXPORTER_OTLP_ENDPOINT` (Protobuf or JSON, with gzip) on `/v1/traces` and `/v1/logs`.
- **Two complementary modes:** Use `drifting run -- <cmd>` for bounded jobs, agents, CI, and sandboxes (zero daemon needed), or `drifting daemon` for long-lived multi-app OTLP ingestion.
- **Dual-format S3 storage:** Litestream streams live WAL frames while active, then checkpoints and uploads a plain, standalone `trace.db` readable without Litestream.

---

## Why not just the OpenTelemetry Collector?

Both listen on `:4318` and offload OTLP from your process, but the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) is a **router to an observability backend**, whereas Drifting is a **self-contained flight recorder where S3 + SQLite *is* the backend**.

- **Query-ready artifacts, not raw S3 dumps:** Every finished run is an indexed SQLite `.db` immediately queryable with `sqlite3`, DuckDB, or `drifting show`, exportable to Perfetto, and portable enough to share directly via an `s3://` link.
- **Live streaming over S3 (~1s):** Tail an agent running inside a locked-down container, CI runner, or sandbox using only an S3 bucket—no inbound ports, Kafka, ClickHouse, or Tempo cluster.
- **Correlated local context:** `drifting run` captures raw `stdout`/`stderr`, exit codes, CPU/RSS samples, and start/end `git diff` patches alongside OTLP spans in the same `.db`, organized into `session_id` → `run_id` → `parent_run_id` lineage.

---

## Next steps

- [Quickstart](quickstart.md) — run your first trace in under a minute
- [CLI Reference](cli.md) — full command & flag documentation
- [Storage & Querying](storage-and-querying.md) — schema, S3 lifecycle, DuckDB, and Perfetto
- [Examples](examples.md) — coding agent demo, multi-model eval suite, and DuckDB analytics
