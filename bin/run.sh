#!/usr/bin/env bash
#
# Runs a load test with server-side sampling alongside it, and collects
# everything into results/<timestamp>/.
#
# Client-side latency and server-side CPU have to be read together. On their own,
# a latency curve that flattens could mean the app is saturated, the Wi-Fi link
# is saturated, or the load generator is. Only the pair distinguishes them.
#
# Usage:
#   bin/run.sh                                  # defaults from config.js
#   VUS=200 HOLD=5m bin/run.sh
#   bin/run.sh scenarios/smoke.js

set -euo pipefail

cd "$(dirname "$0")/.."

SCENARIO="${1:-scenarios/browsing.js}"
# RUN_STAMP lets a caller name the results directory in advance. The runner
# service sets it so it can report the output path the moment a run starts,
# rather than scraping it back out of this script's stdout.
STAMP="${RUN_STAMP:-$(date +%Y%m%d-%H%M%S)}"
OUTDIR="results/${STAMP}"
mkdir -p "$OUTDIR"

echo "==> scenario: $SCENARIO"
echo "==> results:  $OUTDIR"
echo "==> target:   ${CAMPFIRE_URL:-http://100.100.110.47}"

# Record what produced these numbers. A results directory that cannot be tied
# back to a configuration is not evidence of anything.
{
  echo "stamp=$STAMP"
  echo "scenario=$SCENARIO"
  echo "target=${CAMPFIRE_URL:-http://100.100.110.47}"
  echo "generator=$(hostname)"
  echo "k6=$(k6 version 2>/dev/null | head -1)"
  for v in VUS USER_POOL SESSION_SECONDS RAMP_UP HOLD RAMP_DOWN \
           HOT_ROOM_SHARE HOT_ROOM_ID ROOM_SIZE \
           ARRIVAL_RATE ARRIVAL_DURATION SUBSCRIBERS \
           PEOPLE MESSAGE_INTERVAL_SECONDS \
           RAMP_STEPS STEP_HOLD STEP_RAMP \
           THINK_MIN_MS THINK_MAX_MS \
           W_READ_HISTORY W_SWITCH_ROOM W_POST_MESSAGE W_IDLE; do
    echo "$v=${!v:-<config default>}"
  done
} > "$OUTDIR/run-config.txt"

# Start sampling before the load so the trace includes an idle baseline.
bin/sample-server.sh > "$OUTDIR/server.csv" 2> "$OUTDIR/server.log" &
SAMPLER_PID=$!

cleanup() {
  if kill -0 "$SAMPLER_PID" 2>/dev/null; then
    kill "$SAMPLER_PID" 2>/dev/null || true
    wait "$SAMPLER_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

sleep 5

set +e
# Two outputs, for two different jobs:
#   csv  — compact, one line per sample, whole-second timestamps. Read after the
#          run by readout's importer for the per-level breakdown.
#   json — one object per sample with MICROSECOND timestamps. The only source
#          with sub-second resolution, which is what the live chart needs to
#          slide a rolling window smoothly instead of stepping once a second.
k6 run \
  --summary-export "$OUTDIR/summary.json" \
  --out "csv=$OUTDIR/metrics.csv" \
  --out "json=$OUTDIR/metrics.json" \
  "$SCENARIO" 2>&1 | tee "$OUTDIR/k6.log"
K6_STATUS=${PIPESTATUS[0]}
set -e

# Let the sampler capture the recovery tail: how fast CPU and the WAL settle
# after load stops says as much as the peak does.
sleep 10
cleanup

echo
echo "==> k6 exit status: $K6_STATUS (non-zero means a threshold was breached)"
echo "==> peak server CPU (percent of one core; 800 = all 8 cores):"
awk -F, 'NR>1 && $2 != "" { if ($2+0 > max) max = $2+0 } END { printf "    %.1f%%\n", max }' \
  "$OUTDIR/server.csv" 2>/dev/null || echo "    (no samples)"
echo "==> peak WAL size:"
awk -F, 'NR>1 && $5 != "" { if ($5+0 > max) max = $5+0 } END { printf "    %.1f MB\n", max/1048576 }' \
  "$OUTDIR/server.csv" 2>/dev/null || echo "    (no samples)"
echo
echo "==> wrote $OUTDIR/{k6.log,summary.json,metrics.csv,server.csv,run-config.txt}"

exit "$K6_STATUS"
