#!/usr/bin/env bash
#
# Installs the runner as a launchd agent on this Mac, so Readout's "New load
# test" button works without remembering to start anything by hand.
#
#   deploy/install-runner-agent.sh            install (or reinstall) and start
#   deploy/install-runner-agent.sh --uninstall
#
# The agent runs as your login user and binds loopback only. It is not a system
# daemon and needs no sudo.

set -euo pipefail

cd "$(dirname "$0")/.."
HARNESS="$(pwd)"

LABEL=com.deepwa7er.readout-runner
PLIST="$HOME/Library/LaunchAgents/${LABEL}.plist"
TEMPLATE="deploy/${LABEL}.plist"
BINARY="$HARNESS/bin/runner"

if [ "${1:-}" = "--uninstall" ]; then
  echo "==> unloading $LABEL"
  launchctl bootout "gui/$(id -u)/${LABEL}" 2>/dev/null || launchctl unload "$PLIST" 2>/dev/null || true
  rm -f "$PLIST"
  echo "==> removed $PLIST"
  exit 0
fi

# Build if missing or older than its sources, so a fresh checkout does not
# install an agent pointing at a binary that isn't there.
if [ ! -x "$BINARY" ] || [ -n "$(find runner -name '*.go' -newer "$BINARY" 2>/dev/null | head -1)" ]; then
  echo "==> building the runner"
  ( cd runner && go build -o ../bin/runner . )
fi

mkdir -p "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"

echo "==> writing $PLIST"
sed "s|__HOME__|${HOME}|g" "$TEMPLATE" > "$PLIST"

# bootout first so a reinstall replaces a running agent rather than failing with
# "service already loaded".
launchctl bootout "gui/$(id -u)/${LABEL}" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$PLIST"
launchctl enable "gui/$(id -u)/${LABEL}"

# The agent binds this machine's tailnet IPv4, not loopback, so the dashboard on
# the VPS can reach it. Probe the address it actually listens on rather than
# assuming 127.0.0.1 — which is precisely what this check got wrong before.
TAILNET_IP="$(ifconfig 2>/dev/null | awk '/inet 100\./ { print $2; exit }')"
HEALTH_HOST="${TAILNET_IP:-127.0.0.1}"

echo "==> waiting for the runner to answer on ${HEALTH_HOST}:7881"
for _ in $(seq 1 20); do
  if curl -sf -o /dev/null "http://${HEALTH_HOST}:7881/healthz" 2>/dev/null; then
    echo "==> runner is up on http://${HEALTH_HOST}:7881"
    echo "    logs: ~/Library/Logs/readout-runner.log"
    exit 0
  fi
  sleep 0.5
done

echo "!! the runner did not answer within 10s; check ~/Library/Logs/readout-runner.log" >&2
exit 1
