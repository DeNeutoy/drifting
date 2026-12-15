# /// script
# requires-python = ">=3.10"
# dependencies = [
#   "opentelemetry-sdk>=1.46.0",
#   "opentelemetry-exporter-otlp-proto-http>=1.46.0",
# ]
# ///
"""Simulated coding agent emitting standard OpenTelemetry traces and logs to driftingd.

Zero custom drifting SDK imports — uses only standard opentelemetry-sdk + OTLP/HTTP.
Sets `session.id` on the OTel Resource so driftingd groups runs by session
and automatically rolls over to a new linked run after `--session-timeout` of inactivity.

Usage:
    # Terminal 1: start drifting daemon (try a short timeout to see session rollover live)
    ./bin/drifting daemon --session-timeout 10s

    # Terminal 2: live-tail incoming spans and logs
    ./bin/drifting tail

    # Terminal 3: run the demo (run it twice >10s apart to see linked rollover!)
    OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 uv run examples/agent_demo.py --session fix-auth-bug
"""

from __future__ import annotations

import argparse
import os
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


def setup_telemetry(service_name: str, session_id: str):
    resource = Resource.create({
        "service.name": service_name,
        "session.id": session_id,
    })

    # Simple*Processor exports immediately for crisp live streaming.
    tracer_provider = TracerProvider(resource=resource)
    tracer_provider.add_span_processor(SimpleSpanProcessor(OTLPSpanExporter()))
    trace.set_tracer_provider(tracer_provider)

    logger_provider = LoggerProvider(resource=resource)
    logger_provider.add_log_record_processor(SimpleLogRecordProcessor(OTLPLogExporter()))
    logs.set_logger_provider(logger_provider)

    otel_logger = logger_provider.get_logger("agent.demo")
    return trace.get_tracer("agent.demo"), otel_logger, tracer_provider, logger_provider


def run_agent(session_id: str, delay_scale: float) -> None:
    endpoint = os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
    os.environ.setdefault("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)

    tracer, otel_logger, tp, lp = setup_telemetry("coding-agent", session_id)

    def log(body: str, severity: str = "INFO") -> None:
        sev_num = SeverityNumber.ERROR if severity == "ERROR" else SeverityNumber.INFO
        otel_logger.emit(
            timestamp=time.time_ns(),
            severity_number=sev_num,
            severity_text=severity,
            body=body,
        )

    def emit_event(event_name: str, body: dict | str, attributes: dict | None = None) -> None:
        otel_logger.emit(
            event_name=event_name,
            timestamp=time.time_ns(),
            severity_number=SeverityNumber.INFO,
            severity_text="INFO",
            body=body,
            attributes=attributes or {},
        )

    def pause(sec: float) -> None:
        time.sleep(sec * delay_scale)

    print(f"Sending OTLP traces + logs (session={session_id}) to {os.environ['OTEL_EXPORTER_OTLP_ENDPOINT']} ...")

    with tracer.start_as_current_span(
        "agent.task",
        attributes={"task.id": session_id, "repo": "acme/api"},
    ) as root:
        emit_event("gen_ai.user.message", {"content": "Fix expired JWT refresh race condition"})
        log("Starting task: fix expired JWT refresh race condition")
        pause(0.4)

        with tracer.start_as_current_span(
            "llm.completion",
            attributes={
                "gen_ai.system": "anthropic",
                "gen_ai.request.model": "claude-sonnet",
                "gen_ai.usage.input_tokens": 1240,
                "gen_ai.usage.output_tokens": 185,
            },
        ) as sp:
            pause(0.8)
            sp.set_status(Status(StatusCode.OK))
            emit_event("agent.plan", {"steps": ["inspect auth/tokens.py", "reproduce with pytest"]})

        with tracer.start_as_current_span(
            "tool.read_file",
            attributes={"tool.name": "read_file", "file.path": "auth/tokens.py", "lines": 142},
        ) as sp:
            pause(0.3)
            sp.set_status(Status(StatusCode.OK))

        with tracer.start_as_current_span(
            "tool.bash",
            attributes={"tool.name": "bash", "cmd": "pytest tests/test_auth.py", "exit_code": 1},
        ) as sp:
            log("Running pytest tests/test_auth.py")
            pause(0.9)
            log("FAILED tests/test_auth.py::test_concurrent_refresh - AssertionError: 401 != 200", "ERROR")
            sp.add_event("test_failure", {"test": "test_concurrent_refresh"})
            sp.set_status(Status(StatusCode.ERROR, "exit code 1"))

        with tracer.start_as_current_span(
            "llm.completion",
            attributes={
                "gen_ai.system": "anthropic",
                "gen_ai.request.model": "claude-sonnet",
                "gen_ai.usage.input_tokens": 2380,
                "gen_ai.usage.output_tokens": 310,
            },
        ) as sp:
            pause(0.9)
            sp.set_status(Status(StatusCode.OK))
            log("Identified missing lock around refresh_token rotation; patching auth/tokens.py")

        with tracer.start_as_current_span(
            "tool.edit_file",
            attributes={"tool.name": "edit_file", "file.path": "auth/tokens.py", "diff.lines": 14},
        ) as sp:
            pause(0.3)
            emit_event("agent.file.edited", {"path": "auth/tokens.py", "diff_lines": 14})
            sp.set_status(Status(StatusCode.OK))

        with tracer.start_as_current_span(
            "tool.bash",
            attributes={"tool.name": "bash", "cmd": "pytest tests/test_auth.py", "exit_code": 0},
        ) as sp:
            log("Re-running pytest tests/test_auth.py")
            pause(0.8)
            log("12 passed in 0.74s")
            sp.set_status(Status(StatusCode.OK))

        root.set_status(Status(StatusCode.OK))
        log("Task complete")

    tp.shutdown()
    lp.shutdown()
    print("Done.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--session", default="fix-auth-bug", help="logical session ID")
    parser.add_argument("--fast", action="store_true", help="run with 10x shorter delays")
    args = parser.parse_args()
    run_agent(session_id=args.session, delay_scale=0.1 if args.fast else 1.0)
