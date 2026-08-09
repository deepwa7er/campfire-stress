# campfire-stress

Load-testing harness for the self-hosted Campfire (37signals ONCE) instance on
`fedora-1`.

It models **whole user sessions** rather than isolated requests: a virtual user
logs in, opens a room, holds Action Cable subscriptions for the duration, scrolls
back through history, switches rooms and occasionally posts — while every other
user's messages fan out to them over WebSocket.

That shape is the point. Hammering the message endpoint alone would miss what
actually costs Campfire the most: **one write in a large room updates every
membership row and pushes a turbo-stream frame to every connected subscriber.**

---

## Safety: what this points at

The default target is a **throwaway performance instance**, not your real chat.

| | Production | Performance (target) |
|---|---|---|
| Host header | `fedora-1.tailcfab97.ts.net` | `100.100.110.47` |
| `RAILS_ENV` | `production` | `performance` |
| Database | `production.sqlite3` | `performance.sqlite3` |
| Auto-update / backup | on | off |

Both run on `fedora-1` behind the same `kamal-proxy`, which routes purely on the
`Host` header. They share a machine but **not a database** — load test writes
cannot reach real chat history.

> Pointing `CAMPFIRE_URL` at the production hostname will write synthetic
> messages into real, permanently-backed-up chat history. Don't.

The two instances do share CPU, RAM and disk. A heavy run will make production
Campfire feel slow while it lasts.

## Requirements

- `k6` (`brew install k6`) on the machine generating load
- SSH to `fedora-1` (`deepwater@100.100.110.47`) for server-side sampling
- The performance instance running (see *Rebuilding* below)

## Usage

```sh
bin/mint-sessions.sh              # once, and after any rebuild/reseed
bin/seed-rooms.sh                 # once, if using the room-size lever
bin/runner --harness . &          # optional: launch runs from Readout's UI

bin/run.sh scenarios/smoke.js     # sanity check, 1 user, ~20s
bin/run.sh                        # browsing at VUS (default 50)
VUS=100 HOLD=5m bin/run.sh        # steady load at a level you care about

# find the knee
USER_POOL=200 RAMP_STEPS=25,50,100,200 bin/run.sh scenarios/ramp.js

# hold a fixed request rate regardless of how the server responds
ARRIVAL_RATE=50 SUBSCRIBERS=100 bin/run.sh scenarios/arrival.js

# what does a room of this many people cost? (flat, one minute)
PEOPLE=100 bin/run.sh scenarios/chat.js

# measure how cost scales with room size
ROOM_SIZE=1000 bin/run.sh
```

## Launching from a browser

`runner/` is a small Go service that starts runs on this machine, so Readout can
offer a configure-and-launch form instead of you assembling env vars by hand.

```sh
deploy/install-runner-agent.sh     # builds it and installs a launchd agent
cd ~/code/readout && bin/readout   # "New load test" appears when the runner answers
```

The agent (`com.deepwa7er.readout-runner`) starts at login and restarts on crash,
so the button is simply always there. It launches through a login fish shell like
the `source` and `atlas` agents — that is load-bearing rather than cosmetic, since
`bin/run.sh` invokes `k6` from `/opt/homebrew/bin` and launchd's bare default PATH
would fail at the first command.

```sh
deploy/install-runner-agent.sh --uninstall   # remove it
tail -f ~/Library/Logs/readout-runner.log    # what it is doing
bin/runner --harness . &                     # or run it in the foreground instead
```

It is deliberately not a command executor — fixed command, allowlisted scenarios,
every lever parsed and bounded, loopback plus a token. It also runs one test at a
time and kills the whole process group on cancel, including the remote sampler.
See [runner/README.md](runner/README.md).

The dashboard offers launching **only where a runner answers**, so the deployed
instance on the VPS stays read-only.

### Two machines can generate the load

A runner also runs on the wired Fedora desktop, and Readout's launch form asks
which machine to use.

```sh
scp deploy/provision-desktop.sh desktop:/tmp/ && ssh desktop 'bash /tmp/provision-desktop.sh'
```

That box shares a LAN with the Campfire host, where this Mac is on Wi-Fi. Since a
room page is ~400KB, the wireless link can saturate before the application does —
and `bin/sample-server.sh` exists precisely because those two look identical from
the client side. Generating the same load from the wire is the cheapest way to
settle it. The desktop is also 16 cores against a laptop's budget, so it is much
less likely to be the thing that runs out first.

`--machine <key>` is what names a runner; it reaches `bin/run.sh` as
`GENERATOR_MACHINE` and is written into every `run-config.txt`, so results say
which box produced them. Started without it, `bin/run.sh` falls back to the short
hostname — true, but note that **both Fedora boxes here report `fedora`**.

The k6 version is pinned to match across machines. Different versions compute and
emit metrics differently, so two generators on two versions produce numbers that
cannot be compared, which defeats the point of choosing between them.

One test runs at a time **across all machines**. A runner enforces that within
its own process and cannot see the others; the dashboard is the only thing that
can see both, so it refuses the second launch.

## Load models, and why it matters

`browsing.js` and `ramp.js` are **closed-loop**: a virtual user acts, sleeps its
think time, acts again. When the server slows, each VU completes fewer actions —
so the load offered *falls* precisely when the server is struggling. The harness
throttles itself, and an overloaded server looks like one receiving less traffic.

That is the most likely reason the ramp's throughput flattened at ~40 req/s
across both 400 and 800 VUs instead of queueing. **Read the closed-loop results
with that in mind.**

`arrival.js` is **open-model**: `constant-arrival-rate` launches work on a
schedule that ignores latency. If the server cannot keep up, work backs up and
k6 reports **`dropped_iterations`** — the honest overload signal, because it
means the generator could not start work at the rate asked of it.

It runs two scenarios together: `subscribers` (idle clients holding Action Cable
subscriptions, so requests are measured against real broadcast fan-out) and
`requests` (one action per iteration at `ARRIVAL_RATE`/sec). Holding the rate
fixed while varying `SUBSCRIBERS` prices fan-out directly — the change in latency
is what the extra subscribers cost.

`chat.js` sets neither. Its lever is **population**, because in a chat server a
request rate does not pin down the load: five posts a second cost five hundred
deliveries a second in a room of a hundred and fifty in a room of ten. Choosing
people fixes the request rate and the delivery rate together; choosing requests
fixes neither. See below.

| | closed loop | open model | population |
|---|---|---|---|
| scenarios | `browsing.js`, `ramp.js` | `arrival.js` | `chat.js` |
| you set | concurrent users | requests per second | people in the room |
| when the server slows | offered load drops | work queues, iterations drop | deliveries fall behind |
| answers | "does N users feel OK?" | "where does it actually break?" | "what does a room this size cost?" |

## Chat: what a room of N people costs

```sh
PEOPLE=100 bin/run.sh scenarios/chat.js
```

`PEOPLE` is the only lever, and the run is **flat** — there is no ramp. A ramp
answers "when does it break"; this scenario answers "what does a room this size
cost", and averaging across every size passed through on the way up answers
neither. Everyone is present for the whole measured window, so one run describes
one room.

The shape is fixed at **one minute**: 10 seconds for everyone to join, then 50
seconds of chat.

Joining is deliberately outside the measured window. It is not load — it is the
cost of getting N browsers into a room — and it is much larger than the chat that
follows: a room page is ~400KB, so a hundred people arriving move ~40MB in a few
seconds, against a handful of posts per second afterwards. Left inside the
window it would be most of what the window contained.

If someone is still arriving when the window opens, the join budget was too small
for that many people, and the window then holds fewer people than `PEOPLE` claims
— which understates fan-out. That is recorded as a `join_overrun` error rather
than absorbed, so a run that measured a smaller room than it advertised says so
instead of just looking fast.

Everyone shares one clock, taken in `setup()`, so the run ends when it says it
does. Deadlines used to be relative to each VU's own start, which meant a person
joining late intended to stay past the end of the test; none could finish inside
`gracefulStop`, so k6 waited it out in full while those VUs kept posting and kept
being measured. A 50-second test reported its per-second rates over 65 seconds.
**Results from before 2026-08-05 carry that dilution** — divide accordingly.

`MESSAGE_INTERVAL_SECONDS` (default 20) is settable from the CLI but is not a
runner lever and the dashboard does not offer it: it describes how chatty a room
is, not how much capacity you are asking for.

## Room size: the fan-out curve

The stock performance seed produces **one room of 10,000 members and 200 rooms of
18 or fewer** (median: 4). Fan-out was therefore only measurable at two points,
one of which no real account resembles.

`bin/seed-rooms.sh` fills in the middle. It **partitions** the user pool: for size
`S` and pool `P` it creates `ceil(P/S)` rooms and splits users into consecutive
groups of `S`, so every user belongs to exactly one room of each size and load
spreads across rooms rather than piling into one.

```sh
SIZES=10,50,100,500,1000 POOL=800 bin/seed-rooms.sh
ROOM_SIZE=500 bin/run.sh
```

Setting `ROOM_SIZE` makes `HOT_ROOM_SHARE` inert — they are two different ways of
choosing a room, and honouring both would silently mix them. A user who belongs
to no room of the requested size is counted as `no_room_of_size` rather than
skipped, so a mismatched manifest cannot masquerade as a clean run.

Two fan-outs are worth keeping apart when reading the results:

| | scales with | cost |
|---|---|---|
| membership fan-out | room **size** | one `UPDATE` across every membership row |
| subscriber fan-out | connected **VUs** in that room | one turbo-stream frame per client |

`ROOM_SIZE` controls the first directly; the second follows from how many VUs
land in the room.

### Sessions are minted, not logged in

`sessions#create` is rate limited to **10 requests per 3 minutes per IP**. Logging
in a few hundred virtual users is therefore impossible by design — the eleventh
attempt gets a 429, and the run dies in `setup()`.

The performance environment seeds a `Session` row per user for exactly this
reason. `bin/mint-sessions.sh` turns those rows into the signed cookies a browser
would hold, using Rails' own cookie jar inside the container (no salts, keys or
serializers are reimplemented here), and writes them to `sessions.json`.

> **Re-run `bin/mint-sessions.sh` after rebuilding or reseeding the instance.**
> Session tokens are recreated, which invalidates the file. `setup()` probes one
> cookie and aborts with a clear message if it is stale — otherwise every request
> would quietly redirect to the login page and report a fast, clean, meaningless
> run.

`scenarios/smoke.js` still exercises the real login path once, and reports a 429
as a skip rather than a failure.

`bin/run.sh` starts server-side sampling, runs k6, and collects everything into
`results/<timestamp>/`:

| file | contents |
|---|---|
| `k6.log` | full k6 output |
| `summary.json` | machine-readable metric summary |
| `metrics.csv` | every individual sample |
| `server.csv` | server CPU / memory / load / SQLite WAL over time |
| `run-config.txt` | exactly which settings produced this run |

Then break the run down per VU level in **readout**, the Rails dashboard at
`~/code/readout`:

```sh
cd ~/code/readout && bin/readout   # prepares, imports, and serves
# or read published results from anywhere on the tailnet:
#   https://readout.intern.deepwa7er.net   (bin/publish ships them there)
```

k6's own summary aggregates every ramp step into one set of percentiles, which is
exactly where the knee hides — a p95 averaged across 25 and 200 VUs describes
neither. Readout re-buckets samples by the VU count in effect when each was
recorded (read from the `vus` gauge, so it reflects what actually ran, not what
was configured), discards the settling period at each step, joins the result
against server CPU from `server.csv`, and refuses to call a knee an application
limit when the server still had CPU headroom.

**Always run `smoke.js` first.** It asserts every link in the chain — login,
membership-aware room discovery, room render, history pagination, cable
subscription, posting, and fan-out delivery back to a subscriber. A green smoke
run means a red load run is the server's doing, not the harness's.

## Reading the results

Client-side latency alone cannot tell you *what* ran out. Read it against
`server.csv`:

| symptom | likely cause |
|---|---|
| p95 climbs, `cpu_pct` near 800% | app is CPU-saturated (8 cores) |
| p95 climbs, `cpu_pct` low, throughput flat | network-bound — see below |
| `campfire_post_message` climbs, reads flat | SQLite write contention |
| `wal_bytes` grows without settling | writes outrunning checkpointing |
| `campfire_fanout_latency` climbs | broadcast fan-out is the bottleneck |
| `campfire_errors` rising | check `k6.log`; tagged by stage |

`cpu_pct` is percent of **one** core. The box has 8, so 800% is full saturation.

### The Wi-Fi caveat

`fedora-1` is on wireless (`wlp0s20f3`), and a room page is ~400 KB. Read-heavy
load moves real bandwidth — at 10 VUs this harness already pulls ~300 KB/s. It is
entirely possible to saturate the wireless link *before* the app breaks a sweat,
which would look like a server limit but isn't.

This is why `server.csv` exists. **A latency knee with low server CPU is a
network result, not an application result.** Say so in the write-up.

Traffic also traverses Tailscale/WireGuard, since the vhost is the tailnet IP.
That is a deliberate trade: the tailnet address is stable, whereas the LAN IP is
DHCP-assigned and would silently change.

## Key metrics

| metric | meaning |
|---|---|
| `campfire_room_open` | full room render — the heaviest read |
| `campfire_history` | one page of scrollback |
| `campfire_post_message` | message write, including membership fan-out |
| `campfire_fanout_latency` | **end-to-end**: POST issued → broadcast received by a *different* user |
| `campfire_broadcasts_received` | delivered broadcasts; vs. posts, the amplification factor |
| `campfire_cable_connect` / `_subscribe` | WebSocket handshake and subscription confirm |
| `campfire_history_paged` | share of reads that genuinely walked backwards in time |

`campfire_fanout_latency` is only meaningful because every VU shares one clock:
the poster stamps `k6ts:<epoch_ms>` into the message body and subscribers
subtract on receipt.

Watch `campfire_history_paged`. If it collapses, reads are re-fetching the same
page and the read load has quietly stopped being honest.

## Configuration

Everything in `config.js` is overridable by environment variable — see that file
for the full list. The ones that change results most:

| variable | default | effect |
|---|---|---|
| `VUS` | 50 | concurrent users (closed-loop scenarios) |
| `ARRIVAL_RATE` | 20 | requests/sec held fixed (`arrival.js`) |
| `SUBSCRIBERS` | 50 | idle cable clients during an `arrival.js` run |
| `PEOPLE` | 100 | people in the room (`chat.js`); its only lever |
| `MESSAGE_INTERVAL_SECONDS` | 20 | seconds between one person's messages (`chat.js`) |
| `ROOM_SIZE` | unset | target rooms of this membership size; needs `bin/seed-rooms.sh` |
| `ROOMS_FILE` | `../rooms.json` | sized-room manifest; resolved relative to `lib/session.js` |
| `USER_POOL` | 200 | distinct identities used from `sessions.json`; keep ≥ `VUS` |
| `SESSIONS_FILE` | `../sessions.json` | minted cookies; resolved relative to `lib/session.js` |
| `SESSION_SECONDS` | 60 | how long one user session lasts |
| `HOT_ROOM_SHARE` | 0.5 | share of users in the 10k-member room |
| `W_READ_HISTORY` etc. | 5/3/1/4 | action mix weights |
| `THINK_MIN_MS`/`MAX` | 1500/6000 | pacing between actions |

`HOT_ROOM_SHARE` is the most consequential dial. Room 1 (`"Room 0"`) contains all
10,000 seeded users, so posting there triggers a ~10k-row membership update plus
a broadcast to every subscriber. Set it to `0` for a gentler distributed load, or
`1` to concentrate everything on the pathological case.

Sessions come from `sessions.json` rather than logins — see above. Besides the
rate limit, Campfire hashes passwords with bcrypt, so logging in per iteration
would measure bcrypt rather than the browsing paths under test.

## Rebuilding the target from scratch

The performance instance is disposable. To recreate it:

```sh
ssh deepwater@100.100.110.47

# Deploy. RAILS_ENV=performance makes Campfire self-seed 10k users, 201 rooms
# and memberships on boot; --disable-tls because Let's Encrypt cannot validate
# a tailnet address over HTTP-01.
once deploy ghcr.io/basecamp/once-campfire \
  --host 100.100.110.47 \
  --env RAILS_ENV=performance \
  --disable-tls --auto-update=false
```

Then seed message history — the stock performance seed creates **zero** messages,
so `GET /rooms/:id/messages` returns 204 and reads are unrealistically cheap:

```sh
scp bin/seed_messages.rb deepwater@100.100.110.47:/tmp/
ssh deepwater@100.100.110.47
P=$(docker ps --format '{{.Names}}' | grep once-app | head -1)   # pick the performance one
docker cp /tmp/seed_messages.rb $P:/rails/tmp/seed_messages.rb
docker exec -e HOT_COUNT=600 -e OTHER_ROOMS=40 -e OTHER_COUNT=150 \
  $P bin/rails runner /rails/tmp/seed_messages.rb
```

To reset just the data, delete `storage/db/performance.sqlite3*` inside the
container and restart it — `db:prepare` recreates the schema and the seed re-runs
on boot. To remove the instance entirely: `once remove 100.100.110.47`.

## Layout

```
config.js              all tunables, env-overridable
lib/campfire.js        HTTP client (login, sidebar, room, history, post)
lib/cable.js           Action Cable protocol over WebSocket
lib/session.js         one simulated user session, shared by all scenarios
lib/metrics.js         custom metric definitions
scenarios/smoke.js     1-user correctness check
scenarios/browsing.js  steady load at VUS
scenarios/ramp.js      stepped ramp to find the knee (closed loop)
scenarios/arrival.js   fixed request rate + idle subscribers (open model)
scenarios/chat.js      N people in one room, flat, one minute (population)
bin/run.sh             orchestrates k6 + sampling + collection
bin/sample-server.sh   server-side resource sampling over SSH
bin/mint-sessions.sh   generates sessions.json (wraps mint_sessions.rb)
bin/seed-rooms.sh      seeds sized rooms, writes rooms.json (wraps seed_rooms.rb)
bin/seed_rooms.rb      partitions the user pool into rooms of controlled size
runner/                Go service that launches runs for Readout's UI
deploy/                launchd agent template + installer for the runner
bin/runner             built runner binary (gitignored)
bin/mint_sessions.rb   mints signed cookies via Rails' own cookie jar
bin/seed_messages.rb   message backlog seeder (runs via rails runner)
sessions.json          minted cookies (gitignored; regenerate, don't commit)
rooms.json             sized-room manifest (gitignored; regenerate after reseed)
```

## Notes on the implementation

**HTML is parsed with targeted regexes, not k6's `res.html()`.** A room's message
index is ~400 KB; a full goquery parse per read at a few hundred VUs makes the
*load generator* the bottleneck, which silently understates server capacity.

**Room membership is discovered, never guessed.** The performance seed distributes
memberships via `MOD(index, id) = 0`, which is wildly skewed — most users can see
only a slice of the 201 rooms. VUs read their own sidebar; guessing room ids
produces a flood of 404s that would look like load.

**History pages by `created_at`, not by id.** Message ids are not guaranteed to be
chronological, so pagination uses the first message in document order as the
cursor and verifies progress against `data-message-timestamp`.

**Posting sends `Accept: text/vnd.turbo-stream.html`.** `messages#create` responds
with a turbo-stream; without it Rails' format negotiation returns 406.

**`RoomMessagesChannel` needs a signed stream name** minted server-side and
embedded in the room page. It cannot be constructed client-side — by design — so
the harness scrapes it exactly as a browser does.

## Switching what you are measuring

Load tests measure a server, and a results directory that cannot name that
server is not evidence about it. `bin/campfire-variant` deploys a named variant
of Campfire to the performance instance, and `bin/run.sh` stamps whatever is
actually running into every run's `run-config.txt`.

```sh
bin/campfire-variant list             # what variants exist
bin/campfire-variant status           # what is running right now
bin/campfire-variant switch stock     # deploy one and wait for it
```

Variants are declared in `variants.json`: an image or a git ref in
`once-campfire-perf` to build, plus the environment it runs with. Variants that
differ only in environment share one image, so switching between them takes
about six seconds; a new build takes a few minutes.

### Making a new variant

The fork lives at [deepwa7er/once-campfire](https://github.com/deepwa7er/once-campfire),
with `basecamp/once-campfire` as `upstream`. A change to the app is a branch
there and an entry here:

```sh
cd ~/code/once-campfire-perf
git checkout -b variant/my-change    # from main, or from variant/perf-pragma
# ... make the change, ideally behind an environment flag so one image can
#     serve both the change and its absence ...
git commit && git push -u origin variant/my-change
```

Then add it to `variants.json` and switch to it. **Push before switching**: a
switch fetches the fork on the build host and builds the ref *as pushed*, so an
unpushed commit is not what gets measured. A branch that exists only locally
resolves to whatever the build host already had, which is why the remote branch
always wins over a local one of the same name — building a stale ref would
measure code you believed you had replaced and report it under the name of the
code you meant.

Builds use a `git archive` of one resolved commit rather than a checkout, so an
uncommitted edit on the build host can never end up inside a measured image.

All variants deploy to the same `once` app and therefore the same `/storage`
volume, so seeded rooms and minted sessions survive a switch and both sides of
a comparison see the same database. What a switch does not preserve is warmth:
the container restarts with an empty page cache, so give the app a warm-up run
before the one you intend to keep.

Two things this is careful about, both learned the hard way:

- **Every variant states every variable it needs**, including `RAILS_ENV`.
  `once update --env` replaces an app's environment rather than adding to it, so
  a variable left unstated is simply gone — and losing `RAILS_ENV=performance`
  moves the app onto a different, unseeded database while it carries on
  answering normally. A switch verifies what it got and refuses to report
  success otherwise.
- **A run never guesses.** The variant is read off the running container, and a
  run that cannot establish it records `unknown` rather than the name it
  expected.

Comparisons should **interleave** — stock, tuned, stock, tuned at each load
level — rather than running all of one side and then the other. Results on this
hardware drift over a session and recover overnight, so a block design would
attribute that drift to the change.
