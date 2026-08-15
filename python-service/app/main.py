"""FastAPI demo service emitting OTLP-bridged structured logs."""

from __future__ import annotations

import logging
import os
from contextlib import asynccontextmanager

import psycopg
from fastapi import FastAPI
from fastapi.responses import JSONResponse
from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor

from app.telemetry import setup_telemetry

logger = logging.getLogger("python-service")

DATABASE_URL = os.environ.get("DATABASE_URL", "postgres://demo:demo@postgres:5432/demo")


@asynccontextmanager
async def lifespan(app: FastAPI):
    logger_provider = setup_telemetry()
    logger.info("python-service starting")
    try:
        yield
    finally:
        # Flush buffered log records before exit so nothing is lost on SIGTERM.
        logger.info("python-service shutting down, flushing logs")
        logger_provider.shutdown()


app = FastAPI(lifespan=lifespan)


def _connect() -> psycopg.Connection:
    return psycopg.connect(DATABASE_URL, autocommit=True)


@app.get("/health")
def health():
    logger.info("health check")
    return {"status": "ok"}


@app.get("/users")
def users():
    with _connect() as conn, conn.cursor() as cur:
        cur.execute("SELECT id, email, full_name FROM users ORDER BY id")
        rows = [
            {"id": r[0], "email": r[1], "full_name": r[2]} for r in cur.fetchall()
        ]
    logger.info("listed users", extra={"count": len(rows)})
    return rows


@app.get("/slow")
def slow():
    # pg_sleep(0.8) exceeds log_min_duration_statement=500ms, so Postgres
    # writes a slow-query line to its jsonlog.
    with _connect() as conn, conn.cursor() as cur:
        cur.execute("SELECT pg_sleep(0.8)")
        cur.fetchall()
    logger.warning("served deliberately slow request")
    return {"status": "slow-ok"}


@app.get("/error")
def error(msg: str | None = None):
    message = msg or "deliberate error endpoint invoked"
    try:
        raise RuntimeError(message)
    except RuntimeError:
        logger.error(message, exc_info=True, extra={"endpoint": "/error", "kind": "demo-error"})
    return JSONResponse(status_code=500, content={"error": "something went wrong"})


# Create request spans so log records carry trace context.
FastAPIInstrumentor.instrument_app(app)
