#!/usr/bin/env bash
#
# Generates sessions.json: signed session cookies for the seeded performance
# users, so load scenarios can start browsing without logging in.
#
# Campfire rate limits sessions#create to 10 per 3 minutes per IP, so logging in
# a few hundred VUs is impossible by design. The performance environment seeds a
# Session row per user for precisely this reason; this turns those rows into the
# cookies a browser would hold. See bin/mint_sessions.rb.
#
# Re-run this after rebuilding or reseeding the performance instance -- the
# session tokens are recreated, which invalidates any previously minted file.
#
# Usage:
#   bin/mint-sessions.sh              # 500 sessions -> sessions.json
#   SESSION_COUNT=1000 bin/mint-sessions.sh

set -euo pipefail

cd "$(dirname "$0")/.."

HOST="${CAMPFIRE_SSH:-deepwater@100.100.110.47}"
COUNT="${SESSION_COUNT:-500}"
OUT="${SESSIONS_FILE:-sessions.json}"

echo "==> discovering performance container on $HOST"

# Discovered by RAILS_ENV, never by name: the container name carries a deploy
# hash, and this also guarantees we never mint against the production instance.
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
echo "==> minting $COUNT session cookies"

scp -q bin/mint_sessions.rb "$HOST:/tmp/mint_sessions.rb"

ssh "$HOST" bash -s <<REMOTE > "$OUT"
set -uo pipefail
docker cp /tmp/mint_sessions.rb "$CONTAINER:/rails/tmp/mint_sessions.rb" >/dev/null
docker exec -e SESSION_COUNT="$COUNT" "$CONTAINER" bin/rails runner /rails/tmp/mint_sessions.rb
REMOTE

# A truncated or error-page payload here would surface later as a wall of
# unexplained 302s to the login screen, so fail loudly now instead.
if ! head -c 1 "$OUT" | grep -q '\['; then
  echo "error: $OUT does not look like JSON; first bytes:" >&2
  head -c 200 "$OUT" >&2
  exit 1
fi

MINTED=$(grep -o '"user_id"' "$OUT" | wc -l | tr -d ' ')
echo "==> wrote $OUT ($MINTED sessions)"
