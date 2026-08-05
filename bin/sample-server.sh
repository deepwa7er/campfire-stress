#!/usr/bin/env bash
#
# Samples server-side resource usage on fedora-1 during a load run and writes CSV
# to stdout.
#
# This exists because k6's client-side numbers alone cannot distinguish "the app
# is saturated" from "the Wi-Fi link is saturated". fedora-1 is on wireless, so
# without a CPU trace next to the latency trace, a run that flattens out is
# ambiguous and the conclusion would be guesswork.
#
# Columns:
#   ts          unix seconds
#   cpu_pct     container CPU, percent of ONE core (800% = all 8 cores busy)
#   mem_pct     container memory as percent of host RAM
#   load1       host 1-minute load average (all processes, not just Campfire)
#   wal_bytes   SQLite write-ahead log size; growth means write pressure
#   db_bytes    main database file size
#
# Usage:
#   bin/sample-server.sh > results/run/server.csv
#   SAMPLE_INTERVAL=2 bin/sample-server.sh

set -euo pipefail

HOST="${CAMPFIRE_SSH:-deepwater@100.100.110.47}"
INTERVAL="${SAMPLE_INTERVAL:-5}"
# Hard stop for the remote loop. If the local end dies without a clean kill, the
# remote sampler would otherwise keep running on the box indefinitely.
MAX_SECONDS="${SAMPLE_MAX_SECONDS:-3600}"

# The script is fed to a remote `bash -s` on stdin rather than passed as an
# argument: the login shell on fedora-1 is fish, and handing it a quoted
# multi-line payload invites quoting bugs that fail mid-run.
#
# `exec` matters and is not stylistic. Previously this was a pipeline ending in
# ssh, which left ssh as a *child* of this script -- so run.sh killing this
# script's PID terminated the wrapper while the ssh connection, and the remote
# sampling loop behind it, survived and kept appending to the results file. Every
# run leaked one sampler. With exec, this process *becomes* ssh, so the PID run.sh
# holds is the one that matters.
#
# Config is passed via `env` rather than a VAR=value prefix because fish does not
# support that prefix syntax.
exec ssh "$HOST" "env INTERVAL=${INTERVAL} MAX_SECONDS=${MAX_SECONDS} bash -s" <<'REMOTE'
set -uo pipefail

# The container name carries a deploy hash that changes on every redeploy, so it
# is discovered by RAILS_ENV rather than hardcoded. This also guarantees we never
# accidentally sample the production instance.
container=""
for c in $(docker ps --format '{{.Names}}' | grep once-app); do
  if docker exec "$c" printenv RAILS_ENV 2>/dev/null | grep -qx performance; then
    container="$c"
    break
  fi
done

if [ -z "$container" ]; then
  echo "no running container with RAILS_ENV=performance found" >&2
  exit 1
fi

echo "# sampling container=$container interval=${INTERVAL}s" >&2
echo "ts,cpu_pct,mem_pct,load1,wal_bytes,db_bytes"

deadline=$(( $(date +%s) + MAX_SECONDS ))

while [ "$(date +%s)" -lt "$deadline" ]; do
  ts=$(date +%s)

  stats=$(docker stats --no-stream --format '{{.CPUPerc}},{{.MemPerc}}' "$container" 2>/dev/null || echo ",")
  cpu=$(echo "$stats" | cut -d, -f1 | tr -d '%')
  mem=$(echo "$stats" | cut -d, -f2 | tr -d '%')

  load1=$(cut -d' ' -f1 /proc/loadavg)

  sizes=$(docker exec "$container" bash -c 'wal=$(stat -c %s storage/db/performance.sqlite3-wal 2>/dev/null || echo 0); db=$(stat -c %s storage/db/performance.sqlite3 2>/dev/null || echo 0); echo "$wal,$db"' 2>/dev/null || echo "0,0")

  # A write to a closed pipe (the local end went away) must end the loop rather
  # than leave it sampling the box for the rest of MAX_SECONDS.
  echo "$ts,$cpu,$mem,$load1,$sizes" || exit 0
  sleep "$INTERVAL"
done
REMOTE
