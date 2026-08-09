#!/usr/bin/env bash
#
# Sets the Fedora desktop up as a load generator.
#
#   scp deploy/provision-desktop.sh desktop:/tmp/ && ssh desktop 'bash /tmp/provision-desktop.sh'
#
# Run it again whenever this file changes; every step is idempotent.
#
# `--ref <branch>` checks the repositories out at something other than main, for
# trying a change on this box before it is merged.
#
# Why a second generator at all: this box is wired to the same LAN as the
# Campfire host (192.168.0.x), where the Mac is on Wi-Fi. A room page is ~400KB,
# so the wireless link can saturate before the application does — which is a
# result the harness is specifically built to distinguish, and one that is much
# easier to rule out by generating the load from the wire. It also has 16 cores
# and 30GB of RAM against the Mac's laptop budget, so the generator is far less
# likely to be the thing that runs out first.
#
# What this does NOT do is anything needing root. The desktop has no passwordless
# sudo, so the one package install is printed for you to run rather than
# attempted here. Everything else lands under $HOME.

set -euo pipefail

# Pinned to what the Mac runs, deliberately.
#
# k6 changes how it computes and emits metrics between versions, so two
# generators on different versions would produce numbers that are not comparable
# — which defeats the point of being able to choose between them. Check the Mac
# with `k6 version` before changing this.
K6_VERSION=v2.1.0

REF=main
while [ $# -gt 0 ]; do
  case "$1" in
    --ref) REF="$2"; shift 2 ;;
    *)     echo "unknown option: $1" >&2; exit 1 ;;
  esac
done

MACHINE=desktop
PORT=7881
CAMPFIRE_USER=deepwater

# The Campfire host, twice, because the two addresses are not interchangeable.
#
# HTTP goes to the TAILNET address and must keep doing so. Two Campfire
# instances share that box and are told apart *only* by the Host header:
# 100.100.110.47 is the throwaway performance instance, the MagicDNS name is
# real chat. Sending load to the LAN address would carry the wrong Host and
# write junk into real conversations.
#
# SSH goes to the LAN address, and must, because this box and that one are on
# the same wire. Tailscale SSH answers port 22 on the tailnet address and this
# tailnet's ACL runs it in `check` mode, which demands an interactive browser
# approval — so a run started from the dashboard hangs forever at seeding with
# nobody watching. The LAN address reaches plain sshd and authenticates with
# this machine's key.
#
# The cost is that this is a DHCP address. If the lease moves, seeding and
# sampling fail at the start of a run rather than quietly producing bad numbers,
# and the fix is to correct it here.
CAMPFIRE_HTTP_HOST=100.100.110.47
CAMPFIRE_SSH_HOST=192.168.0.132

CODE="${HOME}/code"
HARNESS="${CODE}/campfire-stress"
READOUT="${CODE}/readout"
BIN="${HOME}/.local/bin"
TOKEN_DIR="${HOME}/.config/readout"

# ~/.local/bin is not on this box's PATH and systemd user units get a bare one
# regardless, so every path below is absolute rather than assumed.
PATH_FOR_UNIT="${BIN}:/usr/local/bin:/usr/bin:/bin"

say() { printf '\n==> %s\n' "$1"; }

say "checking what is already here"
for tool in git go curl tar ssh; do
  command -v "$tool" >/dev/null || { echo "!! $tool is missing" >&2; exit 1; }
done
echo "    go $(go version | awk '{print $3}'), $(nproc) cores"

# --- k6 --------------------------------------------------------------------

if [ -x "${BIN}/k6" ] && "${BIN}/k6" version 2>/dev/null | grep -q "${K6_VERSION#v}"; then
  echo "    k6 ${K6_VERSION} already installed"
else
  say "installing k6 ${K6_VERSION} to ${BIN}"
  mkdir -p "$BIN"
  tarball="k6-${K6_VERSION}-linux-amd64"
  tmp="$(mktemp -d)"
  curl -fsSL "https://github.com/grafana/k6/releases/download/${K6_VERSION}/${tarball}.tar.gz" \
    | tar -xz -C "$tmp"
  install -m 0755 "${tmp}/${tarball}/k6" "${BIN}/k6"
  rm -rf "$tmp"
  echo "    $("${BIN}/k6" version)"
fi

# --- the repositories ------------------------------------------------------

clone_or_update() {
  local url="$1" dir="$2"

  if [ ! -d "${dir}/.git" ]; then
    echo "    cloning $(basename "$dir")"
    mkdir -p "$(dirname "$dir")"
    git clone --quiet "$url" "$dir"
  fi

  echo "    $(basename "$dir") -> ${REF}"
  git -C "$dir" fetch --quiet origin
  git -C "$dir" checkout --quiet -B "$REF" "origin/${REF}"
}

say "fetching the harness and the dashboard's publisher"
clone_or_update https://github.com/deepwa7er/campfire-stress.git "$HARNESS"
# readout is cloned for bin/publish and the analysis files it requires. Nothing
# is served from here: this box parses its own results and posts them to the
# dashboard on the VPS. See readout/bin/publish.
clone_or_update https://github.com/deepwa7er/readout.git "$READOUT"

say "building the runner"
( cd "${HARNESS}/runner" && go build -o ../bin/runner . )
echo "    $(ls -lh "${HARNESS}/bin/runner" | awk '{print $5}')"

# --- reaching the machine under test ---------------------------------------

say "checking ssh to the Campfire host over the LAN"
mkdir -p "${HOME}/.ssh"
ssh-keygen -F "$CAMPFIRE_SSH_HOST" >/dev/null 2>&1 || \
  ssh-keyscan -H "$CAMPFIRE_SSH_HOST" >> "${HOME}/.ssh/known_hosts" 2>/dev/null

# Bounded rather than open-ended. The failure this replaced was an ssh that hung
# indefinitely waiting on a browser approval nobody was there to give, and a
# provisioning script that hangs is harder to diagnose than one that fails.
if timeout 20 ssh -o BatchMode=yes -o ConnectTimeout=8 \
     "${CAMPFIRE_USER}@${CAMPFIRE_SSH_HOST}" true 2>/dev/null; then
  echo "    ${CAMPFIRE_USER}@${CAMPFIRE_SSH_HOST} reachable"
else
  cat >&2 <<EOF
!! cannot ssh to ${CAMPFIRE_USER}@${CAMPFIRE_SSH_HOST} without a password.

   The harness needs it for all three of seeding a company, minting sessions and
   sampling server CPU during a run — so a run started from the dashboard would
   fail partway rather than at the start.

   Authorise this box's key, from the Mac:

     ssh desktop cat ~/.ssh/id_ed25519.pub \\
       | ssh laptop 'cat >> ~/.ssh/authorized_keys'

   If it is the ADDRESS that is wrong rather than the key, that box's DHCP lease
   has moved: check \`ip -4 addr\` on it and update CAMPFIRE_SSH_HOST at the top
   of this script. Note that the tailnet address will not work here — Tailscale
   SSH answers port 22 there and this tailnet's ACL runs it in \`check\` mode,
   which waits for a browser approval that a background run will never get.
EOF
  exit 1
fi

# bin/campfire-variant builds images on the Campfire host and reaches it by the
# ssh alias `laptop`, which exists in the Mac's config and not here. Without it,
# switching which build of Campfire is deployed fails from this machine while
# everything else works — a confusing half-capability.
say "adding the 'laptop' ssh alias"
mkdir -p "${HOME}/.ssh"
touch "${HOME}/.ssh/config"
chmod 600 "${HOME}/.ssh/config"
if ! grep -qE '^Host laptop$' "${HOME}/.ssh/config"; then
  cat >> "${HOME}/.ssh/config" <<EOF

# The LAN address rather than the tailnet one, for the reason given in
# deploy/provision-desktop.sh: Tailscale SSH answers port 22 on the tailnet
# address and waits for an interactive approval that a background run cannot give.
Host laptop
    HostName ${CAMPFIRE_SSH_HOST}
    User ${CAMPFIRE_USER}
    IdentityFile ~/.ssh/id_ed25519
    IdentitiesOnly yes
EOF
  echo "    added"
else
  echo "    already present"
fi

# --- publishing ------------------------------------------------------------

say "checking Ruby for the publisher"
# bin/publish parses this machine's results and posts them to the dashboard. It
# is stdlib only — no bundler, no Rails, no database — but the analysis files it
# requires use 3.x syntax.
if command -v ruby >/dev/null && ruby -e 'exit(RUBY_VERSION >= "3.1")' 2>/dev/null; then
  echo "    $(ruby -v)"
else
  cat >&2 <<EOF
!! Ruby 3.1+ is missing, and installing it needs root, which this script does not have.

   Run this, then run this script again:

     sudo dnf install -y ruby

   Without it this box can generate load but cannot publish the results, so
   every run would finish and then be stranded on this disk.
EOF
  exit 1
fi

if [ ! -f "${TOKEN_DIR}/ingest-token" ]; then
  cat >&2 <<EOF
!! no ingest token at ${TOKEN_DIR}/ingest-token

   It is the secret this machine presents when publishing a run. Copy it from
   the dashboard host, from the Mac:

     ssh deepwa7er cat /opt/readout/ingest-token \\
       | ssh desktop 'mkdir -p ${TOKEN_DIR} && cat > ${TOKEN_DIR}/ingest-token && chmod 600 ${TOKEN_DIR}/ingest-token'
EOF
  exit 1
fi
chmod 600 "${TOKEN_DIR}/ingest-token"
echo "    ingest token present"

# --- the service -----------------------------------------------------------

say "installing the runner as a user service"
UNIT_DIR="${HOME}/.config/systemd/user"
mkdir -p "$UNIT_DIR"

cat > "${UNIT_DIR}/campfire-runner.service" <<UNIT
[Unit]
Description=campfire-stress runner — launches load tests on this machine
After=network-online.target

[Service]
Type=exec
Restart=on-failure
RestartSec=3
WorkingDirectory=${HARNESS}

# A user unit inherits almost no PATH, and bin/run.sh shells out to k6, ssh and
# git. k6 in particular lives under \$HOME here rather than in a system path.
Environment=PATH=${PATH_FOR_UNIT}

# Seeding, session minting and CPU sampling all ssh to the Campfire host, and
# from this box that must go over the LAN. Tailscale SSH answers port 22 on the
# tailnet address and this tailnet's ACL runs it in \`check\` mode, so a run
# started from the dashboard would hang at seeding waiting for a browser
# approval nobody is there to give.
#
# HTTP load is NOT redirected: it keeps going to ${CAMPFIRE_HTTP_HOST}, because
# the two Campfire instances on that box are told apart only by the Host header
# and the LAN address would reach real chat.
Environment=CAMPFIRE_SSH=${CAMPFIRE_USER}@${CAMPFIRE_SSH_HOST}

# Stated rather than left to config.js's default. It is the same value, and it
# is the one setting here where being wrong writes into real chat instead of
# failing — so it is worth being able to read it off the unit.
Environment=CAMPFIRE_URL=http://${CAMPFIRE_HTTP_HOST}

# Binds this machine's tailnet IPv4, resolved at startup, so the dashboard on the
# VPS can drive it — the same arrangement as the Mac's launchd agent, and the
# same exposure: a service that starts processes on this box is reachable from
# every device on the tailnet. It is far narrower than an arbitrary command
# endpoint (fixed command, allowlisted scenarios, bounded levers, shared token),
# but it is the same category.
#
# --machine is what the dashboard's picker posts and what bin/run.sh records in
# every run-config.txt, so results can say which box produced them.
ExecStart=${HARNESS}/bin/runner \\
  --harness ${HARNESS} \\
  --addr tailscale:${PORT} \\
  --machine ${MACHINE} \\
  --publish-cmd ${READOUT}/bin/publish

[Install]
WantedBy=default.target
UNIT

systemctl --user daemon-reload
systemctl --user enable --now campfire-runner.service

say "waiting for the runner to answer"
TAILNET_IP="$(ip -o -4 addr show 2>/dev/null | awk '/inet 100\./ { split($4, a, "/"); print a[1]; exit }')"
HEALTH_HOST="${TAILNET_IP:-127.0.0.1}"

for _ in $(seq 1 20); do
  if curl -sf "http://${HEALTH_HOST}:${PORT}/healthz" 2>/dev/null | grep -q '"machine":"'"${MACHINE}"'"'; then
    echo "    runner is up on http://${HEALTH_HOST}:${PORT} as '${MACHINE}'"
    echo
    echo "Provisioned. Remaining, and neither can be done from here:"
    echo "  - loginctl enable-linger ${USER}    (needs root; without it the runner"
    echo "    stops when you log out of the desktop session)"
    echo "  - the dashboard resolves this box by MagicDNS at service start, so"
    echo "    restart readout on the VPS to pick it up: ssh vps systemctl restart readout"
    exit 0
  fi
  sleep 0.5
done

echo "!! the runner did not answer as '${MACHINE}' within 10s" >&2
echo "   journalctl --user -u campfire-runner -n 50" >&2
exit 1
