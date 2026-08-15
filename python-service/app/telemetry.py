"""OpenTelemetry logging + tracing setup for the Python service.

Logs are bridged from the stdlib ``logging`` module to OTLP via the SDK's
``LoggingHandler`` and shipped with an async ``BatchLogRecordProcessor``.
A no-exporter ``TracerProvider`` gives every request a valid trace/span id
for correlation without standing up a tracing backend.
"""

from __future__ import annotations

import logging
import sys

from opentelemetry._logs import set_logger_provider
from opentelemetry.exporter.otlp.proto.grpc._log_exporter import OTLPLogExporter
from opentelemetry.instrumentation.logging import LoggingInstrumentor
from opentelemetry.sdk._logs import LoggerProvider, LoggingHandler
from opentelemetry.sdk._logs.export import BatchLogRecordProcessor
from opentelemetry.sdk.resources import Resource
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.sampling import ALWAYS_ON
from opentelemetry.trace import set_tracer_provider

SERVICE_NAME = "python-service"

# Format the local stdout stream with trace context for parity with the
# OTLP records (which carry trace/span ids natively).
_STDOUT_FORMAT = (
    "%(asctime)s %(levelname)s [%(name)s] "
    "trace_id=%(otelTraceID)s span_id=%(otelSpanID)s %(message)s"
)


def setup_telemetry() -> LoggerProvider:
    """Wire up logging + tracing and return the LoggerProvider for shutdown."""
    resource = Resource.create(
        {
            "service.name": SERVICE_NAME,
            "deployment.environment": "demo",
        }
    )

    # Tracer provider with no exporter: spans recorded, never exported.
    tracer_provider = TracerProvider(resource=resource, sampler=ALWAYS_ON)
    set_tracer_provider(tracer_provider)

    # Injects otelTraceID / otelSpanID onto every stdlib LogRecord so the
    # stdout formatter can print them.
    LoggingInstrumentor().instrument(set_logging_format=False)

    logger_provider = LoggerProvider(resource=resource)
    set_logger_provider(logger_provider)

    # Async batch processor tuned for low latency impact.
    logger_provider.add_log_record_processor(
        BatchLogRecordProcessor(
            OTLPLogExporter(insecure=True),
            max_queue_size=2048,
            max_export_batch_size=512,
            schedule_delay_millis=1000,
        )
    )

    root = logging.getLogger()
    root.setLevel(logging.INFO)

    # Bridge stdlib logging -> OTLP.
    otel_handler = LoggingHandler(level=logging.INFO, logger_provider=logger_provider)
    root.addHandler(otel_handler)

    # Local structured-ish stdout for humans / docker logs.
    stdout_handler = logging.StreamHandler(sys.stdout)
    stdout_handler.setFormatter(
        logging.Formatter(
            _STDOUT_FORMAT,
            defaults={"otelTraceID": "0", "otelSpanID": "0"},
        )
    )
    root.addHandler(stdout_handler)

    return logger_provider
