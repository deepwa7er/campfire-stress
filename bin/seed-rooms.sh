#!/usr/bin/env bash
#
# Seeds rooms at controlled membership sizes and writes rooms.json, the manifest
# scenarios use to target a room of a given size.
#
# The stock performance seed gives you one 10,000-member room and 200 rooms of 18
# or fewer — two points, no curve. This fills the middle in. See bin/seed_rooms.rb
# for the partitioning scheme.
#
# Re-run after rebuilding or reseeding the performance instance; room ids are
# recreated, which invalidates the manifest.
#
# Usage:
#   bin/seed-rooms.sh
#   SIZES=10,100,1000 POOL=800 bin/seed-rooms.sh

set -euo pipefail

cd "$(dirname "$0")/.."

HOST="${CAMPFIRE_SSH:-deepwater@100.100.110.47}"
SIZES="${SIZES:-10,50,100,500,1000}"
POOL="${POOL:-800}"
MESSAGES_PER_ROOM="${MESSAGES_PER_ROOM:-60}"
POWER_LAW="${POWER_LAW:-0}"
POWER_LAW_ALPHA="${POWER_LAW_ALPHA:-1.8}"
POWER_LAW_XM="${POWER_LAW_XM:-2}"
POWER_LAW_MAX="${POWER_LAW_MAX:-1000}"
ROOM_COUNT="${ROOM_COUNT:-300}"
OUT="${ROOMS_FILE:-rooms.json}"

echo "==> discovering performance container on $HOST"

# Discovered by RAILS_ENV, never by name: the container name carries a deploy
# hash, and this also guarantees we never seed the production instance.
CONTAINER=$(ssh "$HOST" bash -s <<'REMOTE'
set -uo pipefail
for c in $(docker ps --format '{{.Names}}' | grep once-app); do
  if docker exec "$c" printenv RAILS_ENV 2>/dev/null | grep -qx performance; then
    echo "$c"
    exit 0
  fi
done
exit 1
REMOTE
)

if [ -z "${CONTAINER:-}" ]; then
  echo "error: no running container with RAILS_ENV=performance found on $HOST" >&2
  exit 1
fi

echo "==> container: $CONTAINER"
if [ "$POWER_LAW" = "1" ] || [ "$POWER_LAW" = "true" ]; then
  echo "==> seeding power-law: $ROOM_COUNT rooms alpha=$POWER_LAW_ALPHA xm=$POWER_LAW_XM max=$POWER_LAW_MAX (pool $POOL)"
else
  echo "==> seeding sizes: $SIZES (pool $POOL, $MESSAGES_PER_ROOM messages/room)"
fi

scp -q bin/seed_rooms.rb "$HOST:/tmp/seed_rooms.rb"

# The script prints the manifest on stdout and progress on stderr, so the
# manifest can be captured cleanly while progress still reaches the terminal.
ssh "$HOST" bash -s <<REMOTE > "$OUT"
set -uo pipefail
docker cp /tmp/seed_rooms.rb "$CONTAINER:/rails/tmp/seed_rooms.rb" >/dev/null
docker exec -e RAILS_LOG_LEVEL=warn -e SIZES="$SIZES" -e POOL="$POOL" \
  -e MESSAGES_PER_ROOM="$MESSAGES_PER_ROOM" \
  -e POWER_LAW="$POWER_LAW" -e POWER_LAW_ALPHA="$POWER_LAW_ALPHA" \
  -e POWER_LAW_XM="$POWER_LAW_XM" -e POWER_LAW_MAX="$POWER_LAW_MAX" \
  -e ROOM_COUNT="$ROOM_COUNT" \
  "$CONTAINER" bin/rails runner /rails/tmp/seed_rooms.rb
REMOTE

if ! head -c 1 "$OUT" | grep -q '{'; then
  echo "error: $OUT does not look like JSON; first bytes:" >&2
  head -c 200 "$OUT" >&2
  exit 1
fi

echo "==> wrote $OUT"
if grep -q powerlaw "$OUT"; then
  echo "    power-law histogram: $(python3 -c "import json; d=json.load(open('$OUT')); print(d.get('__powerlaw_sizes',[])[:5])" 2>/dev/null | head -c 80)"
else
  echo "    sizes available: $(tr -d '{}"' < "$OUT" | tr ',' '\n' | grep -o '^[0-9]*:' | tr -d ':' | tr '\n' ' ')"
fi
