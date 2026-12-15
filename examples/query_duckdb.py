# /// script
# requires-python = ">=3.10"
# dependencies = [
#   "duckdb>=1.1.0",
#   "boto3>=1.35.0",
# ]
# ///
"""Query across multiple drifting trace.db sessions using DuckDB (locally or from S3).

Demonstrates why single-file SQLite artifacts per run are so nice for analytics:
zero ETL, zero ClickHouse/Postgres cluster—just sync finalized `.db` files from S3
(or point at `~/.drifting/sessions`) and run full SQL aggregations & JOINs across
every run with DuckDB's `sqlite_scanner`.

Usage:
    # Query local sessions (~/.drifting/sessions)
    uv run examples/query_duckdb.py

    # Query sessions from an S3 bucket (caches immutable trace.db files locally)
    uv run examples/query_duckdb.py --s3 s3://my-drifting-bucket/sessions

    # Run any ad-hoc SQL query over `all_spans`, `all_logs`, and `all_runs`
    uv run examples/query_duckdb.py --sql "SELECT session_id, COUNT(*) AS spans FROM all_spans GROUP BY 1"
"""

from __future__ import annotations

import argparse
import os
from pathlib import Path
from urllib.parse import urlparse

import duckdb


def sync_finalized_from_s3(s3_uri: str, cache_dir: Path, region: str | None, endpoint: str | None) -> Path:
    """Download finalized `<prefix>/<session>/<run>/trace.db` files from S3 into cache_dir.

    Already-downloaded runs are skipped because finished trace.db objects are immutable.
    """
    import boto3

    parsed = urlparse(s3_uri)
    if parsed.scheme != "s3" or not parsed.netloc:
        raise SystemExit(f"Invalid S3 URI: {s3_uri!r} (expected s3://bucket/prefix)")

    bucket = parsed.netloc
    prefix = parsed.path.lstrip("/")
    if prefix and not prefix.endswith("/"):
        prefix += "/"

    client_kwargs = {}
    if region:
        client_kwargs["region_name"] = region
    if endpoint:
        client_kwargs["endpoint_url"] = endpoint
    s3 = boto3.client("s3", **client_kwargs)

    dest_root = cache_dir / bucket / prefix.strip("/")
    dest_root.mkdir(parents=True, exist_ok=True)

    downloaded = 0
    cached = 0
    paginator = s3.get_paginator("list_objects_v2")
    for page in paginator.paginate(Bucket=bucket, Prefix=prefix):
        for obj in page.get("Contents", []):
            key: str = obj["Key"]
            # Match finalized `<prefix><session>/<run>/trace.db`, skipping Litestream `live/trace.db`
            if not key.endswith("/trace.db") or key.endswith("/live/trace.db"):
                continue
            rel = key[len(prefix):] if prefix else key
            local_path = dest_root / rel
            if local_path.exists() and local_path.stat().st_size == obj["Size"]:
                cached += 1
                continue
            local_path.parent.mkdir(parents=True, exist_ok=True)
            tmp = local_path.with_suffix(".db.tmp")
            s3.download_file(bucket, key, str(tmp))
            tmp.rename(local_path)
            downloaded += 1

    print(f"S3 sync ({s3_uri}): downloaded={downloaded}, cached={cached} -> {dest_root}\n")
    return dest_root


def discover_dbs(root_dir: Path, session_filter: str | None) -> list[tuple[str, str, Path]]:
    dbs: list[tuple[str, str, Path]] = []
    if not root_dir.exists():
        return dbs
    for db_path in sorted(root_dir.rglob("trace.db")):
        run_id = db_path.parent.name
        session_id = db_path.parent.parent.name
        if session_filter and session_id != session_filter:
            continue
        dbs.append((session_id, run_id, db_path))
    return dbs


def sql_quote(s: str) -> str:
    return "'" + s.replace("'", "''") + "'"


def register_views(con: duckdb.DuckDBPyConnection, dbs: list[tuple[str, str, Path]]) -> None:
    """Create unified DuckDB views (`all_spans`, `all_logs`, `all_runs`) across every trace.db."""
    span_selects = []
    log_selects = []
    info_selects = []

    for session_id, run_id, db_path in dbs:
        s_lit = sql_quote(session_id)
        r_lit = sql_quote(run_id)
        p_lit = sql_quote(str(db_path))

        span_selects.append(f"SELECT {s_lit} AS session_id, {r_lit} AS run_id, * FROM sqlite_scan({p_lit}, 'spans')")
        log_selects.append(f"SELECT {s_lit} AS session_id, {r_lit} AS run_id, * FROM sqlite_scan({p_lit}, 'logs')")
        info_selects.append(f"SELECT {s_lit} AS session_id, {r_lit} AS run_id, key, value FROM sqlite_scan({p_lit}, 'session_info')")

    con.execute(f"CREATE VIEW all_spans AS {' UNION ALL '.join(span_selects)}")
    con.execute(f"CREATE VIEW all_logs  AS {' UNION ALL '.join(log_selects)}")
    con.execute(f"""
        CREATE VIEW all_runs AS
        SELECT
            session_id,
            run_id,
            MAX(CASE WHEN key = 'parent_run_id' THEN value END) AS parent_run_id,
            MAX(CASE WHEN key = 'relation'      THEN value END) AS relation,
            COALESCE(CAST(MAX(CASE WHEN key = 'depth' THEN value END) AS INTEGER), 0) AS depth,
            MAX(CASE WHEN key = 'status'        THEN value END) AS status,
            MAX(CASE WHEN key = 'service_name'  THEN value END) AS service_name,
            CAST(MAX(CASE WHEN key = 'start_time_ns' THEN value END) AS BIGINT) AS start_time_ns,
            CAST(MAX(CASE WHEN key = 'end_time_ns'   THEN value END) AS BIGINT) AS end_time_ns
        FROM ({' UNION ALL '.join(info_selects)})
        GROUP BY session_id, run_id
    """)


def print_query(con: duckdb.DuckDBPyConnection, title: str, sql: str) -> None:
    print(f"=== {title} ===")
    rel = con.sql(sql)
    rel.show(max_rows=50, max_width=140)


def main() -> None:
    default_dir = Path(os.environ.get("DRIFTING_SESSIONS_DIR", Path(os.environ.get("DRIFTING_DIR", Path.home() / ".drifting")) / "sessions"))

    parser = argparse.ArgumentParser(description="Cross-session DuckDB analytics over drifting trace.db files")
    parser.add_argument("--dir", type=Path, default=default_dir, help="local sessions directory")
    parser.add_argument("--s3", default="", help="S3 URI to sync finalized trace.db files from (e.g. s3://bucket/sessions)")
    parser.add_argument("--region", default=os.environ.get("DRIFTING_S3_REGION"), help="AWS region for --s3")
    parser.add_argument("--endpoint", default=os.environ.get("DRIFTING_S3_ENDPOINT"), help="custom S3 endpoint URL (R2/MinIO)")
    parser.add_argument("--cache-dir", type=Path, default=Path.home() / ".drifting" / "duckdb-s3-cache", help="local cache dir for --s3")
    parser.add_argument("--session", default="", help="optional session_id filter")
    parser.add_argument("--sql", default="", help="run a custom SQL query over all_spans / all_logs / all_runs")
    args = parser.parse_args()

    root_dir = args.dir
    if args.s3:
        root_dir = sync_finalized_from_s3(args.s3, args.cache_dir, args.region, args.endpoint)

    dbs = discover_dbs(root_dir, args.session or None)
    if not dbs:
        raise SystemExit(f"No trace.db files found under {root_dir}")

    print(f"Loaded {len(dbs)} trace.db runs from {root_dir}\n")

    con = duckdb.connect()
    if ext_dir := os.environ.get("DUCKDB_EXTENSION_DIR"):
        con.execute(f"SET extension_directory = {sql_quote(ext_dir)}")
    con.execute("INSTALL sqlite; LOAD sqlite;")
    register_views(con, dbs)

    if args.sql:
        print_query(con, "Custom Query", args.sql)
        return

    # 1) Model comparison scorecard across all eval tasks
    print_query(
        con,
        "1. Model Scorecard (across all eval tasks)",
        """
        WITH tasks AS (
            SELECT
                session_id,
                run_id,
                trace_id,
                json_extract_string(attributes, '$."eval.model"') AS model,
                CAST(json_extract(attributes, '$."eval.passed"') AS BOOLEAN) AS passed,
                duration_ns / 1e6 AS task_ms
            FROM all_spans
            WHERE name = 'eval.task'
        ),
        llm AS (
            SELECT
                session_id,
                run_id,
                trace_id,
                COUNT(*) AS llm_calls,
                SUM(CAST(json_extract(attributes, '$."gen_ai.usage.input_tokens"') AS BIGINT)) AS in_tokens,
                SUM(CAST(json_extract(attributes, '$."gen_ai.usage.output_tokens"') AS BIGINT)) AS out_tokens,
                SUM(CAST(json_extract(attributes, '$."gen_ai.usage.cost_usd"') AS DOUBLE)) AS cost_usd
            FROM all_spans
            WHERE name = 'llm.completion'
            GROUP BY 1, 2, 3
        )
        SELECT
            t.model,
            COUNT(*) AS tasks,
            SUM(CASE WHEN t.passed THEN 1 ELSE 0 END) AS passed,
            ROUND(100.0 * AVG(CASE WHEN t.passed THEN 1.0 ELSE 0.0 END), 1) AS pass_pct,
            ROUND(AVG(t.task_ms), 1) AS avg_task_ms,
            SUM(l.llm_calls) AS total_llm_calls,
            SUM(l.in_tokens + l.out_tokens) AS total_tokens,
            ROUND(SUM(l.cost_usd), 5) AS total_cost_usd
        FROM tasks t
        LEFT JOIN llm l USING (session_id, run_id, trace_id)
        GROUP BY t.model
        ORDER BY pass_pct DESC, total_cost_usd ASC
        """,
    )

    # 2) Task-by-task matrix
    print_query(
        con,
        "2. Task-by-Task Breakdown",
        """
        SELECT
            json_extract_string(attributes, '$."eval.task"') AS task,
            json_extract_string(attributes, '$."eval.difficulty"') AS difficulty,
            json_extract_string(attributes, '$."eval.model"') AS model,
            CASE WHEN CAST(json_extract(attributes, '$."eval.passed"') AS BOOLEAN) THEN 'PASS' ELSE 'FAIL' END AS result,
            CAST(json_extract(attributes, '$."eval.attempts"') AS INT) AS attempts,
            ROUND(duration_ns / 1e6, 1) AS duration_ms,
            run_id
        FROM all_spans
        WHERE name = 'eval.task'
        ORDER BY task, model
        """,
    )

    # 3) Tool latency & reliability across every run
    print_query(
        con,
        "3. Tool Latency & Error Rate (all runs)",
        """
        SELECT
            json_extract_string(attributes, '$."tool.name"') AS tool,
            COUNT(*) AS calls,
            SUM(CASE WHEN status_code = 2 THEN 1 ELSE 0 END) AS errors,
            ROUND(100.0 * AVG(CASE WHEN status_code = 2 THEN 1.0 ELSE 0.0 END), 1) AS error_pct,
            ROUND(QUANTILE_CONT(duration_ns / 1e6, 0.50), 1) AS p50_ms,
            ROUND(QUANTILE_CONT(duration_ns / 1e6, 0.95), 1) AS p95_ms
        FROM all_spans
        WHERE name LIKE 'tool.%'
        GROUP BY 1
        ORDER BY error_pct DESC, p95_ms DESC
        """,
    )

    # 4) Correlated error logs joined with the exact failing spans
    print_query(
        con,
        "4. Correlated Error Logs (JOIN all_logs <-> all_spans)",
        """
        SELECT
            s.session_id,
            json_extract_string(s.resource_attributes, '$."eval.model"') AS model,
            s.name AS span_name,
            l.severity,
            l.body
        FROM all_logs l
        JOIN all_spans s
          ON l.session_id = s.session_id
         AND l.run_id     = s.run_id
         AND l.span_id    = s.span_id
        WHERE l.severity = 'ERROR'
        ORDER BY s.session_id, model, l.timestamp_ns
        """,
    )


if __name__ == "__main__":
    main()
