# Changelog

## [Unreleased]

### Added

- Single-binary OTLP/HTTP trace, log, and log-based event flight recorder (`drifting`) backed by local SQLite (WAL) with live Litestream streaming and finalized `.db` uploads to S3/R2/MinIO.
- Session/run model (`<session_id>/<run_id>/trace.db`) with `parent_run_id` lineage and automatic inactivity rollover.
- `drifting run -- <cmd>`: zero-daemon command wrapper with automatic OTLP env injection, `stdout`/`stderr` capture, exit code propagation, CPU/RSS sampling, and start/end `git diff` artifacts.
- `drifting daemon` for always-on OTLP ingestion on `:4318`.
- `drifting show` and `drifting export` (Perfetto JSON) supporting run IDs, `--session`, local `.db` paths, and `s3://` URIs (including live streams and `--artifact` extraction).
- `drifting tail` (local and S3 live streaming), `drifting ls` (local and `--remote` S3), and `drifting configure` (interactive `~/.drifting/config.yaml` setup).
- Examples for single-agent tracing (`agent_demo.py`), multi-task evals (`eval_suite.py`), and cross-session DuckDB queries (`query_duckdb.py`).
- Release packaging via GoReleaser, GitHub Actions, and `install.sh`.
