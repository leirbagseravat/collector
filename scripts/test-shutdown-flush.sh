#!/usr/bin/env bash
# Prove there is no log data loss on SIGTERM.
#
# Strategy: emit a uniquely-tagged ERROR log on each service, then IMMEDIATELY
# SIGTERM the service (via `docker compose stop`, well under the 1s batch timer).
# If flush-on-shutdown works, both the sentinel record AND the "shutting down"
# record each service logs during shutdown end up in Elasticsearch.
set -uo pipefail

ES="http://localhost:9200"
GO="http://localhost:8081"
PY="http://localhost:8000"
COMPOSE="docker compose"

STAMP=$(date +%s)
GO_SENTINEL="flush-test-go-${STAMP}"
PY_SENTINEL="flush-test-py-${STAMP}"

echo "Sentinels: ${GO_SENTINEL} / ${PY_SENTINEL}"

# 1. Enqueue a sentinel log record in each service's batch processor.
curl -s -o /dev/null "${GO}/error?msg=${GO_SENTINEL}"
curl -s -o /dev/null "${PY}/error?msg=${PY_SENTINEL}"

# 2. SIGTERM both services right away (before the 1s export timer fires).
echo "Sending SIGTERM to both services..."
$COMPOSE stop go-service python-service >/dev/null 2>&1

# 3. Count matching docs in Elasticsearch.
count_for() {
  local phrase="$1"
  curl -s "${ES}/logs-*/_search" \
    -H 'Content-Type: application/json' \
    -d "{\"size\":0,\"query\":{\"match_phrase\":{\"message\":\"${phrase}\"}}}" \
    | sed -n 's/.*"total":{"value":\([0-9]*\).*/\1/p'
}

# The flushed records must traverse: service -> OTLP -> collector batch (1s)
# -> Elasticsearch -> refresh. Poll (don't guess a fixed sleep) until all four
# expected records are present, or time out.
declare -a LABELS=(
  "go-service sentinel"
  "python-service sentinel"
  "go-service shutdown log"
  "python-service shutdown log"
)
declare -a PHRASES=(
  "$GO_SENTINEL"
  "$PY_SENTINEL"
  "go-service shutting down"
  "python-service shutting down"
)

echo "Polling Elasticsearch for flushed records (up to 40s)..."
fail=1
for attempt in $(seq 1 20); do
  sleep 2
  curl -s -o /dev/null -X POST "${ES}/logs-*/_refresh"
  all_found=1
  for i in "${!PHRASES[@]}"; do
    n=$(count_for "${PHRASES[$i]}")
    [ "${n:-0}" -ge 1 ] || all_found=0
  done
  if [ "$all_found" -eq 1 ]; then fail=0; break; fi
done

echo ""
echo "Verifying flushed records in Elasticsearch:"
for i in "${!PHRASES[@]}"; do
  n=$(count_for "${PHRASES[$i]}")
  n=${n:-0}
  if [ "$n" -ge 1 ]; then
    printf '  PASS  %-40s found %s doc(s)\n' "${LABELS[$i]}" "$n"
  else
    printf '  FAIL  %-40s NOT found\n' "${LABELS[$i]}"
  fi
done

echo ""
if [ "$fail" -eq 0 ]; then
  echo "RESULT: PASS — all records flushed on SIGTERM, no data loss."
else
  echo "RESULT: FAIL — some records were lost on shutdown."
fi

# Restart the stopped services so the demo stays usable.
echo ""
echo "Restarting go-service and python-service..."
$COMPOSE start go-service python-service >/dev/null 2>&1

exit $fail
