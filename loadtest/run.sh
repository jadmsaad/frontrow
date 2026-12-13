#!/usr/bin/env bash
# Runs one load-test scenario against a freshly built environment, then checks
# the outcome. Usage: loadtest/run.sh [one-seat|uniform|skewed|ramp]
#
#   1. rebuild the environment: containers, migrations, a 2,000-seat venue
#   2. run k6           → loadtest/out/<stamp>-<scenario>-{k6.txt,summary.json,outcomes.jsonl}
#   3. save pool stats  → …-metrics.txt
#   4. run loadverify   → …-verify.txt (waits for live holds to expire)
#
# The environment stays up afterwards for inspection: make loadtest-down.
set -euo pipefail

scenario="${1:-skewed}"
cd "$(dirname "$0")/.."

compose="docker compose -f loadtest/compose.yaml"
out="loadtest/out"
prefix="$out/$(date +%Y%m%d-%H%M%S)-$scenario"
mkdir -p "$out"

echo "▶ rebuilding the load-test environment"
$compose down -v --remove-orphans >/dev/null 2>&1 || true
if ! $compose up -d --build --quiet-pull >"$prefix-env.log" 2>&1; then cat "$prefix-env.log" >&2; exit 1; fi
for _ in $(seq 1 120); do
  curl -fs http://localhost:18080/healthz >/dev/null 2>&1 && break
  sleep 1
done
if ! curl -fs http://localhost:18080/healthz >/dev/null 2>&1; then
  echo "environment didn't become healthy:" >&2
  $compose ps -a >&2
  exit 1
fi

# The run's header, for comparing runs (laptop now, AWS in Epic 5).
{
  echo "scenario: $scenario"
  echo "machine:  $(sysctl -n hw.model 2>/dev/null) · $(sysctl -n machdep.cpu.brand_string 2>/dev/null) · $(( $(sysctl -n hw.memsize 2>/dev/null) / 1073741824 )) GB"
  echo "commit:   $(git rev-parse --short HEAD)$(git diff --quiet || echo ' (dirty)')"
  echo "settings: ${K6_ARGS:-defaults}"
} | tee "$prefix-k6.txt"

echo "▶ k6 ($scenario)"
set +e
# shellcheck disable=SC2086 # K6_ARGS holds extra -e flags, split on purpose
k6 run \
  -e SCENARIO="$scenario" -e BASE_URL=http://localhost:18080 ${K6_ARGS:-} \
  --log-format=raw --console-output="$prefix-outcomes.jsonl" \
  --summary-export="$prefix-summary.json" \
  loadtest/booking.js | tee -a "$prefix-k6.txt"
k6_status=${PIPESTATUS[0]}
set -e

curl -s http://localhost:18082/metrics | grep '^db_pool' > "$prefix-metrics.txt" || true

echo "▶ loadverify"
set +e
go run ./services/booking/cmd/loadverify \
  -outcomes "$prefix-outcomes.jsonl" \
  -db "postgres://ticketmaster:ticketmaster@localhost:15432/ticketmaster?sslmode=disable" \
  -redis "redis://localhost:16379/0" \
  | tee "$prefix-verify.txt"
verify_status=${PIPESTATUS[0]}
set -e

echo
echo "results: $prefix-*"
echo "k6 thresholds: $([ "$k6_status" -eq 0 ] && echo passed || echo "FAILED ($k6_status)") · loadverify: $([ "$verify_status" -eq 0 ] && echo passed || echo "FAILED ($verify_status)")"
[ "$k6_status" -eq 0 ] && [ "$verify_status" -eq 0 ]
