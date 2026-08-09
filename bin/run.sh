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

# Which machine is generating the load.
#
# Load can be generated from more than one box, and the numbers cannot be read
# without knowing which: a wired desktop on the target's own LAN and a laptop on
# Wi-Fi are different experiments, and the link saturating is a result this
# harness is specifically built to distinguish from the app saturating.
#
# The runner service passes GENERATOR_MACHINE so the name matches what the
# dashboard calls this box. A run started straight from the CLI has no such
# name, so it falls back to the short hostname — true, and enough to tell one
# generator from another, though note both Fedora boxes here report `fedora`.
MACHINE="${GENERATOR_MACHINE:-$(hostname -s | tr '[:upper:]' '[:lower:]')}"

echo "==> scenario: $SCENARIO"
echo "==> results:  $OUTDIR"
echo "==> machine:  $MACHINE"
echo "==> target:   ${CAMPFIRE_URL:-http://100.100.110.47}"

# Which server produced these numbers.
#
# Read from the box rather than declared here, and reported as `unknown` when it
# cannot be read. The performance instance was swapped to a modified build by
# hand once, with nothing recording it, and working out afterwards which runs
# measured which build meant reading container creation timestamps against an
# uncommitted working tree. A results directory that cannot name its server is
# not evidence about that server.
#
# Set CAMPFIRE_VARIANT_PROBE=0 for a target that is not the variant-managed
# instance; the probe is skipped rather than reporting a variant it invented.
probe_variant() {
  if [ "${CAMPFIRE_VARIANT_PROBE:-1}" != "1" ]; then
    echo "variant=not-probed"
    return
  fi

  local status
  if ! status=$(bin/campfire-variant status 2>/dev/null); then
    echo "variant=unknown"
    return
  fi

  printf '%s\n' "$status" \
    | grep -E '^(variant|image|digest|env)=' \
    | sed 's/^image=/server_image=/; s/^digest=/server_digest=/; s/^env=/server_env=/'
}

VARIANT_LINES=$(probe_variant)
echo "==> server:   $(printf '%s' "$VARIANT_LINES" | tr '\n' ' ')"

# Record what produced these numbers. A results directory that cannot be tied
# back to a configuration is not evidence of anything.
{
  echo "stamp=$STAMP"
  echo "scenario=$SCENARIO"
  echo "target=${CAMPFIRE_URL:-http://100.100.110.47}"
  echo "generator=$(hostname)"
  echo "machine=$MACHINE"
  echo "k6=$(k6 version 2>/dev/null | head -1)"
  printf '%s\n' "$VARIANT_LINES"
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
