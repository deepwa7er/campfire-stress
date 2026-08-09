# runner

A small Go service that launches campfire-stress load tests on the machine it
runs on.

It exists so the [Readout](../../readout) dashboard can start a run from a
browser while the work happens here — where k6 is installed, where the results
directory lives, and where the CPU to generate load actually is.

```sh
go build -o ../bin/runner .
../bin/runner --harness .. --addr 127.0.0.1:7881 --machine mac
```

On first start it writes a random token to `<harness>/.runner-token` (mode 0600).
Readout reads that file.

## Which machine this is

`--machine` names the generator this runner drives, using the same key the
dashboard offers in its machine picker (`mac`, `desktop`). It is passed to
`bin/run.sh` as `GENERATOR_MACHINE` and lands in each run's `run-config.txt`, so
the record on disk says which box produced the numbers — which is the half that
survives, and the half the dashboard imports.

This matters because load can be generated from more than one machine and the
results are not comparable without knowing which. The wired desktop shares a LAN
with the Campfire host; this Mac is on Wi-Fi, and a ~400KB room page can saturate
that link before the application saturates. A run that cannot name its generator
cannot distinguish those.

`/healthz` reports the name too. The dashboard reaches runners **by IP** — a
container on the VPS cannot resolve MagicDNS, so addresses are resolved on the
host and passed in — and an address that has moved is otherwise undetectable:
the wrong box answers happily and its runs are labelled with the machine the
dashboard meant to ask. Naming itself in `/healthz` is what lets the caller
notice.

Left unset, `bin/run.sh` falls back to the short hostname. That is true but not
ideal here: **both Fedora boxes on this tailnet report `fedora`**.

## It is not a command executor

This is the part worth being careful about: an HTTP endpoint on a developer
machine that spawns processes is exactly what a malicious web page would like to
reach. The design is narrow on purpose.

- **The command is fixed.** It always runs `bin/run.sh`. Callers choose a
  scenario by *name* from an allowlist, never by path.
- **Every lever is parsed and re-serialised.** Numbers are bounded, durations
  must match k6's `90s` / `1m30s` shape, lists must be positive integers. A value
  that does not parse never reaches the process, so a shell metacharacter in a
  duration field is rejected rather than passed along.
- **Unknown levers are refused**, rather than forwarded as environment.
- **Loopback only**, plus a shared token in `X-Runner-Token`. The custom header
  matters beyond authentication: a browser cannot set one cross-origin without a
  preflight, and no CORS headers are ever sent — so a hostile page cannot drive
  the service through your own browser.
- `/healthz` is the one unauthenticated route, so a client can tell *down* from
  *rejected* without holding a token.

Bounds are also a correctness feature, not only a safety one. A mistyped `99999`
in the VUs field would exhaust this machine and measure the harness rather than
Campfire; it is rejected with a message instead.

## One run at a time

A second launch gets `409 Conflict`. This is a correctness rule, not resource
politeness: two load tests sharing this machine as the generator and the same
Campfire instance as the target would each measure the other. Overlapping results
are not noisy, they are meaningless.

## Killing the whole tree

`bin/run.sh` spawns k6 *and* an SSH sampler on `fedora-1`. The child is started
in its own process group and cancellation signals the group, so stopping a run
takes down k6, the script, and the remote sampler together.

That is not hypothetical caution. An earlier version of the harness killed only
the parent, which left remote sampling loops running on `fedora-1` for an hour,
appending to finished runs' `server.csv` files and quietly corrupting their peak
figures. The service also terminates any active run on shutdown, so stopping it
never leaves a load test hammering the target unsupervised.

## API

| | |
|---|---|
| `GET /healthz` | liveness + whether a run is active (no token) |
| `GET /scenarios` | the allowlist |
| `GET /runs` | all runs this process has started, newest first |
| `POST /runs` | start a run — `{"scenario":"browsing","levers":{"VUS":"50"},"note":"..."}` |
| `GET /runs/{id}` | one run's state |
| `GET /runs/{id}/log` | tail of the harness output, as plain text |
| `GET /runs/{id}/progress` | the live series the dashboard charts |
| `POST /runs/{id}/cancel` | terminate the process group |

`progress` reports `duration_s`, how long the run is expected to last, so the
chart can size its x-axis once instead of rescaling as data arrives. It is
derived from the run's own shape — the scenario plus whichever duration levers
were set — and the shapes are mirrored from the scenarios in `progress.go`. If a
scenario's stages change, that mirror has to change with it: enterprise runs were
reported as chat's fixed sixty seconds while actually running for nearly three
minutes, and the chart stretched for the whole run.

A run's `id` is also its results directory name: the service sets `RUN_STAMP`, so
it knows the output path the moment the run starts rather than scraping it back
out of the logs.

State is in memory. Restarting the service forgets the run list, but nothing is
lost — `results/<id>/` on disk is the durable record, and Readout imports from
there.

## progress.json

When a run finishes, the same payload `GET /runs/{id}/progress` serves is written
to `results/<id>/progress.json`, and Readout imports it alongside the CSV.

That file is what lets the dashboard draw the *same* two charts for a finished
run as it drew while the run was in flight. Until it existed the series lived
only in this process's memory, so the historical page had to show something else
entirely, and one run looked like two different runs depending on which page you
arrived by. The point of the file is that both views are now the same numbers
from the same code, rather than a second implementation of this arithmetic that
would have to stay in agreement with it.

It is recomputed from the finished files rather than serialised out of the live
accumulators, which have only read as far as the last poll, and it is written
before publishing — publishing is what imports the run, so a payload written
afterwards would land too late to be picked up.

Runs that finished before this existed have no such file. Rebuild them:

```sh
../bin/runner --harness .. --rebuild-progress                     # every run
../bin/runner --harness .. --rebuild-progress results/20260807-115115
```

Rebuilding reads the run's configuration back out of its `run-config.txt` — the
scenario, the levers, and the stamp that is also its start time — so it works for
runs this process never saw. It is deterministic, so it is also how every run
picks up a change to the arithmetic in `rolling.go`; without it, only runs that
happen afterwards would. A run with no `metrics.json` (k6's sub-second output)
cannot be rebuilt at all and is reported as skipped rather than written empty.

## Variants

The dashboard can also switch which build of Campfire the next run measures.

| | |
|---|---|
| `GET /variants` | what may be deployed, what is deployed, and whether a switch is running |
| `POST /variants/{name}/switch` | deploy one of them |

This is the only place the service reaches beyond its own machine, and it is as
narrow as the rest of it. A caller names a **variant from `variants.json`** and
nothing else — never an image, a ref, a host or a command — so the worst it can
do is deploy one of the builds the manifest already describes. The name is
checked against the manifest before anything runs, and `bin/campfire-variant` is
executed directly rather than through a shell, so there are two independent
reasons a name cannot become an argument to something else.

`current` is read off the machine under test on every call rather than
remembered here, because this service does not own that state: reporting the
last variant it was *asked* for would be confidently wrong exactly when someone
has deployed by hand. It reports `variant=unknown` in that case.

Switching is asynchronous — it redeploys a container and may build an image
first — so `POST` returns `202` and the caller polls `GET /variants` for
`state`.

Two refusals, and they are the same rule from both sides:

- A switch is refused with `409` while a run is active. It restarts the
  application under test, so doing it mid-run produces one run that measured two
  different servers and cannot say which.
- A run is refused with `409` while a switch is in flight, for the same reason.

### What "failed" means

A run whose k6 thresholds were crossed exits non-zero, and that is a **result**,
not a broken run: the run completed and every number it produced is good. The
run reports `threshold_breach: true` so a dashboard can say which of the two it
is, because the process state alone cannot — and calling the most interesting
run of the day "failed" is worse than saying nothing.

Note that only some scenarios declare thresholds at all. `chat`, `arrival` and
`smoke` do not, so they never report a breach however slow the server was; the
numbers are still in the results either way.

### Publish states

`""` → `pending` → `publishing` → `published` (or `failed`).

`pending` is set the moment a run finishes, before the final progress payload is
computed — which reads k6's whole output and takes seconds on a long run. A
watcher that saw the empty string during that gap concluded nothing was coming
and offered to publish results that were already on their way. Runs that nothing
will publish — a cancelled one, or any run when no `--publish-cmd` is configured
— stay at `""`, which is what makes "ask for it by hand" the right offer there.
