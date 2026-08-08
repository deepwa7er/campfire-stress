#!/usr/bin/env bash
#
# Builds the performance instance into a company of a given size, and mints a
# session for every employee.
#
#   bin/seed-company.sh --employees 300     build a 300-person company
#   bin/seed-company.sh --check             print the size currently seeded
#
# WHAT THIS REPLACES:
#
# bin/seed-rooms.sh layers rooms onto Campfire's own performance seed, which is
# fixed at 10,000 users and one room containing all of them. A run then chose
# how many of those to bring online, so the number you asked for was a fraction
# of a company you did not choose. Here the number IS the company: everyone it
# creates is online during a run, and every room is drawn from them.
#
# WHY IT IS SAFE TO RUN:
#
# The container is found by RAILS_ENV=performance, never by name, so this cannot
# be pointed at the production Campfire by accident. It then destroys everything
# in that database — the previous company is replaced wholesale rather than
# adjusted, because leaving any of it behind makes the next measurement a
# mixture of two companies.
#
# --check prints the seeded size, or nothing at all when the database is not a
# finished company: the marker it reads is written only after a seed completes,
# so a seed that died halfway reads as unseeded rather than as whatever size it
# was aiming for. That is what stops a run measuring a half-built database.
#
# "Completes" includes the sessions. The marker is written HERE, after minting
# and after checking that a session exists for every employee — not by the Ruby
# that builds the rooms, which used to write it three seconds before the
# sessions were made. A company nobody can log into is not a finished company,
# and a marker written before the last step certifies work that has not
# happened yet.

set -euo pipefail

cd "$(dirname "$0")/.."

HOST="${CAMPFIRE_SSH:-deepwater@100.100.110.47}"
MARKER="/rails/storage/seeded-company.json"
OUT="${ROOMS_FILE:-rooms.json}"

EMPLOYEES=""
CHECK=false

while [ $# -gt 0 ]; do
  case "$1" in
    --employees) EMPLOYEES="${2:?--employees needs a number}"; shift 2 ;;
    --check)     CHECK=true; shift ;;
    -h|--help)   awk 'NR>1 && /^#/ { sub(/^# ?/, ""); print; next } NR>1 { exit }' "$0"; exit 0 ;;
    *)           echo "unknown argument: $1 (try --help)" >&2; exit 1 ;;
  esac
done

# Discovered by RAILS_ENV, never by name: the container name carries a deploy
# hash, and this also guarantees we never seed the production instance.
find_container() {
  ssh "$HOST" bash -s <<'REMOTE'
set -uo pipefail
for c in $(docker ps --format '{{.Names}}' | grep once-app); do
  if docker exec "$c" printenv RAILS_ENV 2>/dev/null | grep -qx performance; then
    echo "$c"
    exit 0
  fi
done
exit 1
REMOTE
}

CONTAINER=$(find_container) || true
if [ -z "${CONTAINER:-}" ]; then
  echo "error: no running container with RAILS_ENV=performance found on $HOST" >&2
  exit 1
fi

if [ "$CHECK" = true ]; then
  # Silent and empty when there is no finished company, so a caller can treat
  # "no output" as "reseed needed" without parsing an error.
  ssh "$HOST" "docker exec $CONTAINER cat $MARKER 2>/dev/null" 2>/dev/null || true
  exit 0
fi

[ -n "$EMPLOYEES" ] || { echo "error: --employees is required (or --check)" >&2; exit 1; }

echo "==> container: $CONTAINER"
echo "==> building a company of $EMPLOYEES employees (this replaces the current one)"

scp -q bin/seed_company.rb "$HOST:/tmp/seed_company.rb"

# The script prints the manifest on stdout and progress on stderr, so the
# manifest can be captured while progress still reaches the terminal — and the
# runner service reads those progress lines to say what a seed is doing.
ssh "$HOST" bash -s <<REMOTE > "$OUT"
set -uo pipefail
docker cp /tmp/seed_company.rb "$CONTAINER:/rails/tmp/seed_company.rb" >/dev/null
docker exec -e RAILS_LOG_LEVEL=warn \
  -e EMPLOYEES="$EMPLOYEES" \
  -e ROOMS_PER_EMPLOYEE="${ROOMS_PER_EMPLOYEE:-1.5}" \
  -e POWER_LAW_ALPHA="${POWER_LAW_ALPHA:-1.8}" \
  -e POWER_LAW_XM="${POWER_LAW_XM:-2}" \
  -e MESSAGES_PER_ROOM="${MESSAGES_PER_ROOM:-60}" \
  -e HISTORY_SHARE="${HISTORY_SHARE:-0.1}" \
  "$CONTAINER" bin/rails runner /rails/tmp/seed_company.rb
REMOTE

if ! head -c 1 "$OUT" | grep -q '{'; then
  echo "error: $OUT does not look like a manifest; first bytes:" >&2
  head -c 200 "$OUT" >&2
  exit 1
fi

echo "==> wrote $OUT"

# Sessions are per employee and are invalidated by the reseed above, so this is
# not a separate step a caller can forget: a company without cookies cannot be
# logged into, and every run would fail its session probe.
echo "==> minting a session for every employee"
SESSION_COUNT="$EMPLOYEES" bin/mint-sessions.sh

# Counted rather than assumed. A short pool does not fail a run, it makes
# virtual users share identities — which is how a 2,000-employee run measured
# 1,000 employees being used twice each and reported it as 2,000.
MINTED=$(python3 -c "import json; print(len(json.load(open('sessions.json'))))")
if [ "$MINTED" -ne "$EMPLOYEES" ]; then
  echo "error: minted $MINTED sessions for a company of $EMPLOYEES — refusing to mark it ready" >&2
  exit 1
fi

# The marker, last, and nothing after it. Written from the manifest the seed
# printed, into the container, because that is where --check reads it from.
echo "==> recording a company of $EMPLOYEES as ready"
ssh "$HOST" "docker exec -i $CONTAINER sh -c 'cat > $MARKER'" < "$OUT"

echo "==> a company of $EMPLOYEES is ready"
