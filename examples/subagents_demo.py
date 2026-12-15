# /// script
# requires-python = ">=3.10"
# dependencies = [
#   "opentelemetry-sdk>=1.46.0",
#   "opentelemetry-exporter-otlp-proto-http>=1.46.0",
# ]
# ///
"""Parallel sub-agents demo using nested `drifting run` + automatic DRIFTING_CONTEXT linking.

Demonstrates how an orchestrator agent spawns 3 parallel child sub-agents without any
SQLite write contention or Litestream split-brain:
  - Each sub-agent runs inside its own `drifting run` (1 writer = 1 isolated trace.db).
  - Nested `drifting run` automatically inherits DRIFTING_CONTEXT from the parent,
    attaching to the same session with `parent_run_id`, `relation=subagent`, and `depth=1`.
  - The orchestrator forwards W3C `TRACEPARENT` from each `spawn.subagent` span so child
    runs record `parent_trace_id` / `parent_span_id` and link their OTLP spans too.
  - Zero custom drifting SDK imports — pure standard OpenTelemetry + subprocesses.

Usage:
    # Run the orchestrator + 3 parallel sub-agents
    ./bin/drifting run --session refactor-auth -- uv run examples/subagents_demo.py

    # List the parent run and all 3 parallel child runs
    ./bin/drifting ls --session refactor-auth

    # Inspect the parent run (includes a `Sub-agents (3):` summary)
    ./bin/drifting show --session refactor-auth

    # Query across the orchestrator + all sub-agents in one SQL view with DuckDB
    uv run examples/query_duckdb.py --session refactor-auth --sql "
      SELECT run_id, parent_run_id, relation, depth, status
      FROM all_runs
      ORDER BY start_time_ns
    "
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time

from opentelemetry import logs, trace
from opentelemetry.exporter.otlp.proto.http.log_exporter import OTLPLogExporter
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.logs import SeverityNumber
from opentelemetry.sdk.logs import LoggerProvider
from opentelemetry.sdk.logs.export import SimpleLogRecordProcessor
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.trace import Status, StatusCode
from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator


WORKERS = [
    {
        "role": "explore-auth",
        "task": "Trace JWT refresh paths across auth/tokens.py and middleware",
        "tool": "tool.read_file",
        "tool_attrs": {"file.path": "auth/tokens.py", "lines": 142},
        "event": "agent.finding",
        "finding": {"file": "auth/tokens.py", "issue": "unlocked concurrent refresh rotation"},
        "tokens_in": 1420,
        "tokens_out": 240,
        "delay": 0.6,
    },
    {
        "role": "check-migrations",
        "task": "Verify token revocation table indexes and schema safety",
        "tool": "tool.grep",
        "tool_attrs": {"pattern": "refresh_tokens", "matches": 7},
        "event": "agent.finding",
        "finding": {"table": "refresh_tokens", "status": "unique index present"},
        "tokens_in": 980,
        "tokens_out": 155,
        "delay": 0.45,
    },
    {
        "role": "write-tests",
        "task": "Add concurrent JWT refresh regression test and run pytest",
        "tool": "tool.bash",
        "tool_attrs": {"cmd": "pytest tests/test_auth_concurrency.py", "exit_code": 0},
        "event": "agent.tests.written",
        "finding": {"file": "tests/test_auth_concurrency.py", "passed": 6},
        "tokens_in": 1850,
        "tokens_out": 410,
        "delay": 0.75,
    },
]


def setup_telemetry(service_name: str):
    attrs = {"service.name": service_name}
    if sid := os.environ.get("DRIFTING_SESSION_ID"):
        attrs["session.id"] = sid
    resource = Resource.create(attrs)

    tp = TracerProvider(resource=resource)
    tp.add_span_processor(SimpleSpanProcessor(OTLPSpanExporter()))
    trace.set_tracer_provider(tp)

    lp = LoggerProvider(resource=resource)
    lp.add_log_record_processor(SimpleLogRecordProcessor(OTLPLogExporter()))
    logs.set_logger_provider(lp)

    return trace.get_tracer(service_name), lp.get_logger(service_name), tp, lp


def find_drifting_bin(explicit: str) -> str:
    if explicit:
        return explicit
    repo_bin = Path(__file__).resolve().parent.parent / "bin" / "drifting"
    if repo_bin.exists():
        return str(repo_bin)
    found = shutil.which("drifting")
    if found:
        return found
    raise SystemExit("could not find drifting binary (build with `make build` or pass --drifting-bin)")


def run_worker(role: str, delay_scale: float) -> None:
    spec = next((w for w in WORKERS if w["role"] == role), None)
    if spec is None:
        raise SystemExit(f"unknown worker role: {role}")

    tracer, otel_logger, tp, lp = setup_telemetry(f"subagent-{role}")

    # Extract W3C TRACEPARENT from env (if forwarded by orchestrator) so OTLP spans
    # share the parent's trace_id and parent_span_id across trace.db files.
    parent_ctx = None
    if tp_header := os.environ.get("TRACEPARENT"):
        parent_ctx = TraceContextTextMapPropagator().extract({"traceparent": tp_header})

    def emit_event(name: str, body: dict) -> None:
        otel_logger.emit(
            event_name=name,
            timestamp=time.time_ns(),
            severity_number=SeverityNumber.INFO,
            severity_text="INFO",
            body=body,
        )

    print(f"[{role}] starting (run={os.environ.get('DRIFTING_RUN_ID', '-')}, ctx={os.environ.get('DRIFTING_CONTEXT', '-')})")

    with tracer.start_as_current_span(
        f"subagent.{role}",
        context=parent_ctx,
        attributes={"gen_ai.agent.name": role, "task": spec["task"]},
    ) as root:
        with tracer.start_as_current_span(
            "llm.completion",
            attributes={
                "gen_ai.system": "anthropic",
                "gen_ai.request.model": "claude-sonnet",
                "gen_ai.usage.input_tokens": spec["tokens_in"],
                "gen_ai.usage.output_tokens": spec["tokens_out"],
            },
        ) as sp:
            time.sleep(spec["delay"] * 0.5 * delay_scale)
            sp.set_status(Status(StatusCode.OK))

        with tracer.start_as_current_span(spec["tool"], attributes=spec["tool_attrs"]) as sp:
            time.sleep(spec["delay"] * 0.5 * delay_scale)
            emit_event(spec["event"], spec["finding"])
            sp.set_status(Status(StatusCode.OK))

        root.set_status(Status(StatusCode.OK))

    print(f"[{role}] finished")
    tp.shutdown()
    lp.shutdown()


def run_orchestrator(drifting_bin: str, delay_scale: float) -> None:
    tracer, otel_logger, tp, lp = setup_telemetry("orchestrator")
    script_path = str(Path(__file__).resolve())

    def emit_event(name: str, body: dict) -> None:
        otel_logger.emit(
            event_name=name,
            timestamp=time.time_ns(),
            severity_number=SeverityNumber.INFO,
            severity_text="INFO",
            body=body,
        )

    print(
        f"[orchestrator] session={os.environ.get('DRIFTING_SESSION_ID', '-')} "
        f"run={os.environ.get('DRIFTING_RUN_ID', '-')} "
        f"spawning {len(WORKERS)} parallel sub-agents..."
    )

    def spawn_one(spec: dict, parent_otel_ctx) -> tuple[str, int]:
        role = spec["role"]
        with tracer.start_as_current_span(
            "spawn.subagent",
            context=parent_otel_ctx,
            attributes={"gen_ai.agent.name": role, "task": spec["task"]},
        ) as sp:
            # Propagate W3C TRACEPARENT to the child `drifting run` process.
            # Notice we do NOT pass --session or --parent: nested `drifting run`
            # reads DRIFTING_CONTEXT automatically!
            carrier: dict[str, str] = {}
            TraceContextTextMapPropagator().inject(carrier)
            child_env = os.environ.copy()
            if "traceparent" in carrier:
                child_env["TRACEPARENT"] = carrier["traceparent"]

            cmd = [
                drifting_bin,
                "run",
                "--no-git",
                "--name",
                role,
                "--",
                sys.executable,
                script_path,
                "--worker",
                role,
            ]
            if delay_scale < 1.0:
                cmd.append("--fast")

            proc = subprocess.run(cmd, env=child_env)
            if proc.returncode == 0:
                sp.set_status(Status(StatusCode.OK))
            else:
                sp.set_status(Status(StatusCode.ERROR, f"exit code {proc.returncode}"))
            return role, proc.returncode

    with tracer.start_as_current_span("agent.orchestrate", attributes={"subagent.count": len(WORKERS)}) as root:
        emit_event("agent.plan", {"parallel_subagents": [w["role"] for w in WORKERS]})
        otel_ctx = trace.set_span_in_context(root)

        with ThreadPoolExecutor(max_workers=len(WORKERS)) as pool:
            futures = [pool.submit(spawn_one, spec, otel_ctx) for spec in WORKERS]
            results = [f.result() for f in futures]

        failed = [role for role, code in results if code != 0]
        emit_event("agent.summary", {"completed": len(results) - len(failed), "failed": failed})
        if failed:
            root.set_status(Status(StatusCode.ERROR, f"failed subagents: {failed}"))
        else:
            root.set_status(Status(StatusCode.OK))

    tp.shutdown()
    lp.shutdown()
    print("[orchestrator] all sub-agents finished.")


def main() -> None:
    parser = argparse.ArgumentParser(description="Parallel sub-agents demo for drifting")
    parser.add_argument("--worker", default="", help="internal flag: run as a specific sub-agent role")
    parser.add_argument("--drifting-bin", default="", help="path to drifting binary (default: ./bin/drifting or PATH)")
    parser.add_argument("--fast", action="store_true", help="run with 10x shorter delays")
    args = parser.parse_args()

    delay_scale = 0.1 if args.fast else 1.0
    if args.worker:
        run_worker(args.worker, delay_scale)
    else:
        run_orchestrator(find_drifting_bin(args.drifting_bin), delay_scale)


if __name__ == "__main__":
    main()
