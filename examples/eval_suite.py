# /// script
# requires-python = ">=3.10"
# dependencies = [
#   "opentelemetry-sdk>=1.46.0",
#   "opentelemetry-exporter-otlp-proto-http>=1.46.0",
# ]
# ///
"""Multi-task coding-agent evaluation harness emitting standard OTLP traces + logs.

Runs 4 realistic coding tasks across 2 models (8 total runs), grouping runs by
task thread (`eval-<task>`) so each (task, model) execution becomes its own
self-contained `trace.db` streamed live to S3 (or stored locally).

After running this suite, analyze all runs together with DuckDB:
    uv run examples/query_duckdb.py
    # or directly from S3:
    uv run examples/query_duckdb.py --s3 s3://my-bucket/sessions

Usage:
    # Terminal 1: start drifting daemon
    ./bin/drifting daemon

    # Terminal 2 (optional): live-tail the eval suite
    ./bin/drifting tail

    # Terminal 3: run the eval suite
    OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/eval_suite.py
"""

from __future__ import annotations

import argparse
import json
import os
import random
import socket
import time
from dataclasses import dataclass
from pathlib import Path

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


@dataclass(frozen=True)
class ModelSpec:
    name: str
    provider: str
    input_cost_per_1k: float
    output_cost_per_1k: float
    latency_mult: float
    pass_bias: float


MODELS: dict[str, ModelSpec] = {
    "claude-sonnet": ModelSpec(
        name="claude-sonnet",
        provider="anthropic",
        input_cost_per_1k=0.003,
        output_cost_per_1k=0.015,
        latency_mult=1.15,
        pass_bias=0.92,
    ),
    "gpt-4o-mini": ModelSpec(
        name="gpt-4o-mini",
        provider="openai",
        input_cost_per_1k=0.00015,
        output_cost_per_1k=0.0006,
        latency_mult=0.65,
        pass_bias=0.68,
    ),
}


@dataclass(frozen=True)
class EvalTask:
    id: str
    repo: str
    target_file: str
    test_cmd: str
    difficulty: str
    failure_msg: str


TASKS: list[EvalTask] = [
    EvalTask(
        id="fix-jwt-refresh",
        repo="acme/api",
        target_file="auth/tokens.py",
        test_cmd="pytest tests/test_auth.py",
        difficulty="medium",
        failure_msg="AssertionError: concurrent refresh returned 401 instead of 200",
    ),
    EvalTask(
        id="sql-n-plus-one",
        repo="acme/billing",
        target_file="billing/invoices.py",
        test_cmd="pytest tests/test_invoice_queries.py",
        difficulty="easy",
        failure_msg="AssertionError: expected <= 3 SQL queries, observed 47",
    ),
    EvalTask(
        id="flaky-websocket-test",
        repo="acme/realtime",
        target_file="ws/hub.py",
        test_cmd="pytest tests/test_ws_reconnect.py -k reconnect",
        difficulty="hard",
        failure_msg="TimeoutError: client did not receive replay frame within 500ms",
    ),
    EvalTask(
        id="rate-limiter-burst",
        repo="acme/edge",
        target_file="middleware/ratelimit.py",
        test_cmd="pytest tests/test_ratelimit.py",
        difficulty="hard",
        failure_msg="AssertionError: token bucket allowed 13 requests in 10-req burst window",
    ),
]


def finish_run_via_socket(run_id: str) -> None:
    """Best-effort finalize over drifting daemon Unix socket so trace.db compacts & uploads immediately."""
    base = Path(os.environ.get("DRIFTING_DIR", Path.home() / ".drifting"))
    sock_path = base / "driftingd.sock"
    if not sock_path.exists():
        return
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
            s.settimeout(5.0)
            s.connect(str(sock_path))
            s.sendall((json.dumps({"action": "finish", "run_id": run_id}) + "\n").encode())
            s.recv(4096)
    except OSError:
        pass


def run_single_eval(
    base_endpoint: str,
    task: EvalTask,
    model: ModelSpec,
    rng: random.Random,
    delay_scale: float,
) -> tuple[str, bool]:
    thread_id = f"eval-{task.id}"
    ts = time.strftime("%Y%m%d-%H%M%S", time.gmtime())
    run_id = f"{ts}-{model.name}-{rng.randrange(0x1000, 0xFFFF):04x}"

    headers = {"X-Drifting-Run": run_id}
    traces_url = f"{base_endpoint.rstrip('/')}/t/{thread_id}/v1/traces"
    logs_url = f"{base_endpoint.rstrip('/')}/t/{thread_id}/v1/logs"

    resource = Resource.create({
        "service.name": "eval-harness",
        "gen_ai.conversation.id": thread_id,
        "eval.model": model.name,
        "eval.task": task.id,
        "eval.difficulty": task.difficulty,
    })

    tp = TracerProvider(resource=resource)
    tp.add_span_processor(SimpleSpanProcessor(OTLPSpanExporter(endpoint=traces_url, headers=headers)))

    lp = LoggerProvider(resource=resource)
    lp.add_log_record_processor(SimpleLogRecordProcessor(OTLPLogExporter(endpoint=logs_url, headers=headers)))

    tracer = tp.get_tracer("eval.harness")
    otel_logger = lp.get_logger("eval.harness")

    def log(body: str, severity: str = "INFO") -> None:
        sev_map = {
            "INFO": SeverityNumber.INFO,
            "WARN": SeverityNumber.WARN,
            "ERROR": SeverityNumber.ERROR,
        }
        otel_logger.emit(
            timestamp=time.time_ns(),
            severity_number=sev_map.get(severity, SeverityNumber.INFO),
            severity_text=severity,
            body=body,
        )

    def pause(sec: float) -> None:
        time.sleep(max(0.005, sec * delay_scale))

    # Determine outcome deterministically per (task, model) with rng
    diff_penalty = {"easy": 0.0, "medium": 0.08, "hard": 0.28}[task.difficulty]
    will_pass = rng.random() < max(0.15, model.pass_bias - diff_penalty)
    needs_retry = (not will_pass) or (task.difficulty != "easy" and rng.random() < 0.65)
    max_attempts = 2 if needs_retry else 1

    passed = False
    with tracer.start_as_current_span(
        "eval.task",
        attributes={
            "eval.task": task.id,
            "eval.model": model.name,
            "eval.difficulty": task.difficulty,
            "repo": task.repo,
        },
    ) as root:
        log(f"Starting eval task={task.id} model={model.name} difficulty={task.difficulty}")

        # Initial exploration: grep + read_file
        with tracer.start_as_current_span(
            "tool.grep",
            attributes={"tool.name": "grep", "query": task.id.split("-")[0], "matches": rng.randint(4, 18)},
        ) as sp:
            pause(0.08)
            sp.set_status(Status(StatusCode.OK))

        with tracer.start_as_current_span(
            "tool.read_file",
            attributes={"tool.name": "read_file", "file.path": task.target_file, "lines": rng.randint(90, 260)},
        ) as sp:
            pause(0.07)
            sp.set_status(Status(StatusCode.OK))

        for attempt in range(1, max_attempts + 1):
            in_toks = rng.randint(1400, 3200) * attempt
            out_toks = rng.randint(220, 680)
            cost_usd = round(
                (in_toks / 1000.0) * model.input_cost_per_1k
                + (out_toks / 1000.0) * model.output_cost_per_1k,
                6,
            )

            with tracer.start_as_current_span(
                "llm.completion",
                attributes={
                    "gen_ai.system": model.provider,
                    "gen_ai.request.model": model.name,
                    "gen_ai.usage.input_tokens": in_toks,
                    "gen_ai.usage.output_tokens": out_toks,
                    "gen_ai.usage.cost_usd": cost_usd,
                    "eval.attempt": attempt,
                },
            ) as sp:
                pause(rng.uniform(0.25, 0.55) * model.latency_mult)
                sp.set_status(Status(StatusCode.OK))
                log(f"Attempt {attempt}: generated patch for {task.target_file} ({out_toks} output tokens)")

            with tracer.start_as_current_span(
                "tool.edit_file",
                attributes={
                    "tool.name": "edit_file",
                    "file.path": task.target_file,
                    "diff.lines": rng.randint(6, 32),
                    "eval.attempt": attempt,
                },
            ) as sp:
                pause(0.06)
                sp.set_status(Status(StatusCode.OK))

            attempt_passes = will_pass and (attempt == max_attempts)
            exit_code = 0 if attempt_passes else 1
            with tracer.start_as_current_span(
                "tool.bash",
                attributes={
                    "tool.name": "bash",
                    "cmd": task.test_cmd,
                    "tool.exit_code": exit_code,
                    "eval.attempt": attempt,
                },
            ) as sp:
                log(f"Running: {task.test_cmd}")
                pause(rng.uniform(0.18, 0.40))
                if attempt_passes:
                    log(f"PASSED {task.test_cmd}")
                    sp.set_status(Status(StatusCode.OK))
                    passed = True
                else:
                    log(f"FAILED {task.test_cmd} — {task.failure_msg}", "ERROR")
                    sp.add_event("test_failure", {"cmd": task.test_cmd, "attempt": attempt})
                    sp.set_status(Status(StatusCode.ERROR, f"exit code {exit_code}"))

            if passed:
                break

        root.set_attribute("eval.passed", passed)
        root.set_attribute("eval.score", 1.0 if passed else 0.0)
        root.set_attribute("eval.attempts", max_attempts)
        if passed:
            root.set_status(Status(StatusCode.OK))
            log(f"Completed task={task.id} model={model.name}: PASS (attempts={max_attempts})")
        else:
            root.set_status(Status(StatusCode.ERROR, task.failure_msg))
            log(f"Completed task={task.id} model={model.name}: FAIL after {max_attempts} attempts", "WARN")

    tp.shutdown()
    lp.shutdown()
    finish_run_via_socket(run_id)
    return run_id, passed


def main() -> None:
    parser = argparse.ArgumentParser(description="Run a multi-task coding-agent eval suite emitting OTLP to drifting")
    parser.add_argument(
        "--endpoint",
        default=os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318"),
        help="drifting daemon OTLP/HTTP base URL",
    )
    parser.add_argument(
        "--models",
        default="claude-sonnet,gpt-4o-mini",
        help="comma-separated model names to evaluate",
    )
    parser.add_argument("--seed", type=int, default=42, help="RNG seed for reproducible eval outcomes")
    parser.add_argument("--fast", action="store_true", help="run with 10x shorter delays")
    args = parser.parse_args()

    rng = random.Random(args.seed)
    model_names = [m.strip() for m in args.models.split(",") if m.strip()]
    delay_scale = 0.1 if args.fast else 1.0

    print(f"Running eval suite ({len(TASKS)} tasks x {len(model_names)} models) -> {args.endpoint}\n")

    for model_name in model_names:
        if model_name not in MODELS:
            raise SystemExit(f"Unknown model {model_name!r}. Available: {', '.join(MODELS)}")
        spec = MODELS[model_name]
        for task in TASKS:
            run_id, passed = run_single_eval(args.endpoint, task, spec, rng, delay_scale)
            badge = "PASS" if passed else "FAIL"
            print(f"  [{badge}]  {model_name:<15}  {task.id:<22}  run={run_id}")

    print("\nDone! Query across all runs with:")
    print("  uv run examples/query_duckdb.py")


if __name__ == "__main__":
    main()
