#!/usr/bin/env bash
# Generate sample traffic across both services: healthy requests, DB reads,
# ERROR-level logs, and a Postgres slow query.
set -uo pipefail

GO="http://localhost:8081"
PY="http://localhost:8000"

echo "Generating sample traffic..."

hit() {
  local url="$1"
  local code
  code=$(curl -s -o /dev/null -w '%{http_code}' "$url")
  printf '  %-45s -> %s\n' "$url" "$code"
}

# Wait for both apps to answer (they build/start after infra is healthy).
echo "Waiting for services to accept requests..."
for i in $(seq 1 60); do
  g=$(curl -s -o /dev/null -w '%{http_code}' "$GO/healthz" || true)
  p=$(curl -s -o /dev/null -w '%{http_code}' "$PY/health" || true)
  if [ "$g" = "200" ] && [ "$p" = "200" ]; then break; fi
  sleep 2
done

# Normal traffic (info-level logs + DB reads).
for _ in $(seq 1 8); do
  hit "$GO/healthz"
  hit "$GO/items"
  hit "$PY/health"
  hit "$PY/users"
done

# A Postgres slow query (> log_min_duration_statement).
echo "Triggering slow queries (Postgres slow-query log)..."
hit "$PY/slow"
hit "$PY/slow"

# ERROR-level logs on both services.
echo "Triggering ERROR-level logs..."
for _ in $(seq 1 4); do
  hit "$GO/error"
  hit "$PY/error"
done

echo "Done. Logs should appear in Grafana within a few seconds."
