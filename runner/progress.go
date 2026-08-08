package main

import (
	"bufio"
	"encoding/csv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Live progress for a run in flight: is the server keeping up, and how hard is
// it working?
//
// Accumulated incrementally rather than recomputed from a tail of metrics.csv.
// The tail approach was cheap but wrong in two visible ways: the x-axis only
// ever covered the last ~50 seconds, so the chart was a keyhole that scrolled
// rather than a picture of the run; and when the tail happened to hold few
// samples the series thinned out or emptied, making the chart flicker.
//
// Reading only the bytes appended since the last poll is cheaper still — this
// machine is the load generator and must not be slowed down by something
// watching it — while keeping the whole run on screen.
const bucketSeconds = 10

// Requests are counted per SECOND, not per latency bucket.
//
// Counting needs no sample population the way a percentile does, so there is
// nothing to gain from grouping — and grouping actively hurts here: a ten-second
// average smooths away the second-to-second movement that shows what the server
// is really doing right now.
const requestBucketSeconds = 1

// The fixed shape of an arrival run, mirroring scenarios/arrival.js: build up to
// the target rate over rampSeconds, then hold it for holdSeconds.
const rampSeconds = 20
const holdSeconds = 30

// The fixed shape of a chat run, mirroring scenarios/chat.js: everyone joins at
// once, then the room chats at a flat rate. There is no ramp, so nothing here
// feeds targetSeries — a chat run's target line is measured demand, not a
// predicted curve. These only size the chart's x-axis.
//
// Mirrored constants rather than a value read back from the scenario, matching
// how arrival's shape is already handled. If either shape changes, both places
// have to change.
const chatJoinSeconds = 10
const chatChatSeconds = 50

// The shape of a ramping-VUs run, mirroring config.js: climb to VUS over
// RAMP_UP, hold it for HOLD, then come back down over RAMP_DOWN. Used by
// browsing.js and enterprise.js, and every part of it is a lever, so these are
// only the defaults for the parts a caller did not set.
const defaultRampUpSeconds = 30
const defaultHoldSeconds = 120
const defaultRampDownSeconds = 15

// The shape of a stepped ramp, mirroring scenarios/ramp.js: ramp into each step,
// hold it, and finally come back to zero over a fixed twenty seconds.
const defaultStepRampSeconds = 20
const defaultStepHoldSeconds = 90
const defaultRampStepCount = 4 // RAMP_STEPS defaults to 25,50,100,200
const rampFinishSeconds = 20

// A smoke run is a single iteration through every path, so it has no configured
// duration at all. Twenty seconds is what one takes in practice; it exists only
// to give the axis a width before the first point arrives, and the axis grows if
// the run outlives it.
const smokeSeconds = 20

// runShape is everything the progress computation needs to know about a run:
// enough to size the axes, choose a target series, and place t=0.
//
// Stated as its own type rather than taken from *Run so the same computation
// serves both callers. A run in flight has its shape in the registry; a
// finished one has only its results directory, and the registry is in memory
// and forgets every run when the service restarts. See shapeFromConfig.
type runShape struct {
	Scenario  string
	Levers    map[string]string
	StartedAt time.Time
}

func (r *Run) shape() runShape {
	return runShape{Scenario: r.Scenario, Levers: r.Levers, StartedAt: r.StartedAt}
}

// scenarioDuration is how long this run is expected to last, so the chart can
// size its x-axis before the data reaches the end.
//
// Read from the run's own levers rather than the scenario name alone. Getting
// this wrong is not cosmetic: the chart sizes its axis once and then only ever
// grows it, so an under-estimate makes the frame stretch continuously as data
// arrives — the "breathing" rescale the fixed axis exists to prevent. Enterprise
// runs were charted against chat's fixed sixty seconds while actually running
// over three minutes, which did exactly that.
//
// The shapes are mirrored from the scenarios rather than read back out of them.
// If a scenario's shape changes, it has to change here too.
func scenarioDuration(shape runShape) float64 {
	switch shape.Scenario {
	case "chat":
		// No ramp: everyone joins, then the room chats for a fixed window.
		return chatJoinSeconds + chatChatSeconds

	case "arrival":
		// Fixed in the scenario itself, not settable.
		return rampSeconds + holdSeconds

	case "smoke":
		return smokeSeconds

	case "ramp":
		steps := leverListLength(shape, "RAMP_STEPS", defaultRampStepCount)
		perStep := leverSeconds(shape, "STEP_RAMP", defaultStepRampSeconds) +
			leverSeconds(shape, "STEP_HOLD", defaultStepHoldSeconds)
		return float64(steps)*perStep + rampFinishSeconds

	default:
		// browsing and enterprise: ramp up, hold, ramp down.
		return leverSeconds(shape, "RAMP_UP", defaultRampUpSeconds) +
			leverSeconds(shape, "HOLD", defaultHoldSeconds) +
			leverSeconds(shape, "RAMP_DOWN", defaultRampDownSeconds)
	}
}

// leverSeconds reads a duration lever ("90s", "2m", "1m30s") in seconds.
//
// Falls back to the scenario's own default whenever the lever is absent or
// unparseable, which is the same value k6 would have used: a lever is only ever
// present here if the runner's allowlist already accepted its shape.
func leverSeconds(shape runShape, name string, fallback float64) float64 {
	raw, ok := shape.Levers[name]
	if !ok || raw == "" {
		return fallback
	}

	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed.Seconds()
}

// leverListLength counts the entries in a comma-separated lever such as
// RAMP_STEPS, which decides how many holds a stepped ramp performs.
func leverListLength(shape runShape, name string, fallback int) int {
	raw, ok := shape.Levers[name]
	if !ok || raw == "" {
		return fallback
	}

	count := 0
	for _, field := range strings.Split(raw, ",") {
		if strings.TrimSpace(field) != "" {
			count++
		}
	}
	if count == 0 {
		return fallback
	}
	return count
}

type Point struct {
	T float64 `json:"t"` // seconds since the run started
	V float64 `json:"v"`
}

type Progress struct {
	// Requests the server finished per second: one point every 33ms, each
	// counting the preceding full second. Smooth enough to animate, wide enough
	// that each value still means something. See rolling.go.
	Rps []Point `json:"rps"`

	// Messages delivered per second: the same rolling window applied to
	// broadcasts. For a chat server this is the real workload -- one message
	// into a room of N people costs one request and N deliveries.
	Deliveries []Point `json:"deliveries"`

	// Average milliseconds between a message being sent and arriving on someone
	// else's screen. The number that decides whether a room is usable: a server
	// can deliver almost everything and still be seconds behind.
	DeliveryLatency []Point `json:"delivery_latency"`

	// Milliseconds between points, so the browser knows how fast to play them.
	StepMs int `json:"step_ms"`

	// How long the run will last, in seconds. Sent so the chart can size its
	// axes once, up front, instead of rescaling as data arrives -- a frame that
	// keeps resizing makes the line look like it is moving when it is not.
	DurationS float64 `json:"duration_s"`

	// p95 request latency in milliseconds, bucketed, for the whole run so far.
	Latency []Point `json:"latency"`

	// Container CPU as a percentage of ONE core. Included because latency alone
	// cannot say *why*: a knee with CPU headroom is not a compute limit.
	CPU []Point `json:"cpu"`

	// What was asked for, so the chart can show the gap between requested and
	// achieved -- which is the entire question an open-model run answers.
	TargetRps float64 `json:"target_rps"`

	// Requests k6 could not even launch. If this is non-zero the GENERATOR ran
	// out of capacity, and the shortfall is not the server's fault.
	Dropped int `json:"dropped"`

	// Every request the harness has sent so far, and how many of them the
	// application never answered at all.
	//
	// Live because waiting for them is waiting to find out whether the server
	// is still there: an unanswered request is not a slow one. The dashboard
	// recomputes both from the same file after the run and must agree.
	Requests   int `json:"requests"`
	Unanswered int `json:"unanswered"`

	// The rate the test intended to send, second by second -- rising through the
	// ramp, then flat.
	//
	// Drawn as a series rather than a flat line at the target, because a flat
	// line claims the full rate was being sent from the first second and makes
	// the ramp invisible. Reading that as "it never sent less than the target"
	// is the correct reading of a chart that was wrong.
	TargetSeries []Point `json:"target_series"`

	LatestRps     float64 `json:"latest_rps"`
	LatestLatency float64 `json:"latest_latency"`
	LatestCPU     float64 `json:"latest_cpu"`
	HostCores     int     `json:"host_cores"`
}

// fedora-1's core count, used to render CPU as a share of the whole box.
const hostCores = 8

// progressState is the per-run accumulator. Raw samples are kept only for
// buckets still receiving data; once a bucket is complete it collapses to a
// single number, so memory stays flat however long a run lasts.
type progressState struct {
	offset int64               // bytes of metrics.csv already consumed
	open   map[int64][]float64 // bucket -> raw latency samples, still filling
	closed map[int64]float64   // bucket -> p95, final

	// Completed requests per bucket. Counting is enough -- every http_reqs row
	// in k6's output represents one finished request.
	requests map[int64]int

	// The same rows totalled, and how many of them the application never
	// answered at all. Reported while the run is still going because a page
	// that can only show these afterwards makes you wait to learn the one thing
	// that says whether the server is up: a request that got no answer is not a
	// slow request, it is an absent server.
	completed  int
	unanswered int

	// Which column of metrics.csv holds the HTTP status, learned from the
	// header rather than assumed, so a change to k6's column order cannot
	// silently start counting the wrong field. -1 until the header is seen.
	statusIndex int

	// Iterations k6 abandoned because it had no free VU to run them.
	dropped int
}

// Statuses that mean the application never answered.
//
// These are not "errors" in the sense a 4xx is. A 404 or a 500 is the app
// responding -- it received the request, ran, and decided something. Every
// status here means it did not: 0 is no response at all, and the 5xx three are
// answers the proxy invented because the app produced none. Mirrors
// Analysis::UNANSWERED_STATUSES in readout, which counts the same thing from
// the same file after the run.
var unansweredStatuses = map[int]bool{0: true, 502: true, 503: true, 504: true}

func newProgressState() *progressState {
	return &progressState{
		open:        map[int64][]float64{},
		closed:      map[int64]float64{},
		requests:    map[int64]int{},
		statusIndex: -1,
	}
}

func (reg *Registry) Progress(run *Run) Progress {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	if run.progress == nil {
		run.progress = newProgressState()
	}
	if run.rolling == nil {
		run.rolling = newRollingState()
	}

	return computeProgress(
		filepath.Join(reg.harnessDir, run.ResultsDir),
		run.shape(),
		run.progress,
		run.rolling,
	)
}

// computeProgress reads whatever the given accumulators have not yet consumed
// and builds the payload from everything they hold.
//
// The accumulators are arguments rather than locals because a run in flight
// keeps its own across polls, reading only the bytes appended since the last
// one. A finished run is handed fresh accumulators instead, which read the
// whole files in a single pass; both then arrive here, so a live payload and a
// stored one are the same numbers produced by the same code. See writeProgress.
func computeProgress(dir string, shape runShape, prog *progressState, rolling *rollingState) Progress {
	prog.consume(filepath.Join(dir, "metrics.csv"), shape.StartedAt.Unix())
	rolling.consume(filepath.Join(dir, "metrics.json"))

	target := leverFloat(shape, "ARRIVAL_RATE")

	out := Progress{
		HostCores:       hostCores,
		TargetRps:       target,
		Dropped:         prog.dropped,
		Requests:        prog.completed,
		Unanswered:      prog.unanswered,
		TargetSeries:    nil, // filled in below, once the data's extent is known
		Rps:             rolling.series(),
		Deliveries:      rolling.deliverySeries(),
		DeliveryLatency: rolling.latencySeries(),
		StepMs:          int(rollingStep / 1e6),
		DurationS:       scenarioDuration(shape),
		Latency:         prog.series(),
		CPU:             cpuSeries(filepath.Join(dir, "server.csv"), shape.StartedAt.Unix()),
	}

	if n := len(out.Rps); n > 0 {
		out.LatestRps = out.Rps[n-1].V
	}
	if n := len(out.Latency); n > 0 {
		out.LatestLatency = out.Latency[n-1].V
	}
	if n := len(out.CPU); n > 0 {
		out.LatestCPU = out.CPU[n-1].V
	}

	// Sampled to the same 33ms grid as the data, so the two lines align.
	//
	// Which target depends on what the run is doing: a request test aims at a
	// rate you chose, a chat test aims at the deliveries implied by the number
	// of people present.
	if leverFloat(shape, "PEOPLE") > 0 {
		// Measured demand, not predicted: see rolling.go's neededSeries.
		out.TargetSeries = rolling.neededSeries()
	} else if n := len(out.Rps); n > 0 {
		out.TargetSeries = targetSeries(target, out.Rps[n-1].T)
	}

	return out
}

// consume reads whatever has been appended since the last call.
func (s *progressState) consume(path string, start int64) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || info.Size() <= s.offset {
		return // nothing new
	}

	if _, err := file.Seek(s.offset, io.SeekStart); err != nil {
		return
	}

	reader := bufio.NewReader(file)
	consumed := s.offset

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			// A trailing fragment means k6 is mid-write. Leave the offset before
			// it so the line is read whole on the next poll rather than parsed
			// in halves.
			break
		}
		consumed += int64(len(line))

		// The header names the columns. Seen once, on the first read, because a
		// fresh accumulator starts at offset zero.
		if strings.HasPrefix(line, "metric_name,") {
			s.statusIndex = columnIndex(line, "status")
			continue
		}

		if strings.HasPrefix(line, "http_reqs,") {
			if at, err := strconv.ParseInt(strings.SplitN(line, ",", 4)[1], 10, 64); err == nil {
				if bucket := (at - start) / requestBucketSeconds; bucket >= 0 {
					s.requests[bucket]++
				}
			}

			s.completed++
			if s.neverAnswered(line) {
				s.unanswered++
			}
			continue
		}

		if strings.HasPrefix(line, "dropped_iterations,") {
			s.dropped++
			continue
		}

		if !strings.HasPrefix(line, "http_req_duration,") {
			continue
		}
		parts := strings.SplitN(line, ",", 4)
		if len(parts) < 3 {
			continue
		}
		at, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			continue
		}
		value, err := strconv.ParseFloat(parts[2], 64)
		if err != nil {
			continue
		}

		bucket := (at - start) / bucketSeconds
		if bucket < 0 {
			continue
		}
		s.open[bucket] = append(s.open[bucket], value)
	}

	s.offset = consumed
	s.closeCompleted()
}

// columnIndex finds a named column in the header row.
func columnIndex(header, name string) int {
	for i, column := range strings.Split(strings.TrimSpace(header), ",") {
		if column == name {
			return i
		}
	}
	return -1
}

// neverAnswered reports whether an http_reqs row is a request the application
// produced no response for.
//
// Parsed as CSV rather than split on commas, because the status sits past
// fields that genuinely contain them -- `error` in particular, which is only
// populated on exactly the failures being counted here. Affordable because it
// is one parse per request row rather than per line.
//
// A row that cannot be read is not counted. Guessing either way would be worse:
// an inflated count invents an outage and a dropped row hides one.
func (s *progressState) neverAnswered(line string) bool {
	if s.statusIndex < 0 {
		return false
	}

	fields, err := csv.NewReader(strings.NewReader(line)).Read()
	if err != nil || s.statusIndex >= len(fields) {
		return false
	}

	// Parsed strictly: k6 leaves this empty when there was no response, and
	// Atoi("") failing is what keeps an empty field from reading as status 0 --
	// which is itself one of the statuses being looked for.
	status, err := strconv.Atoi(fields[s.statusIndex])
	if err != nil {
		return false
	}

	return unansweredStatuses[status]
}

// closeCompleted collapses every bucket older than the newest one into its p95
// and releases the raw samples.
func (s *progressState) closeCompleted() {
	newest := int64(-1)
	for bucket := range s.open {
		if bucket > newest {
			newest = bucket
		}
	}

	for bucket, values := range s.open {
		if bucket < newest {
			s.closed[bucket] = percentile(values, 95)
			delete(s.open, bucket)
		}
	}
}

// rpsSeries returns one point per second: requests completed in that second.
//
// The newest second is excluded because it is still filling — including it would
// draw a sharp drop at the right-hand edge on every single poll, looking like a
// collapse that is not happening. k6 flushes its CSV about once a second, so
// dropping exactly one keeps the line honest without lagging noticeably.
func (s *progressState) rpsSeries() []Point {
	if len(s.requests) == 0 {
		return nil
	}

	newest := int64(-1)
	for bucket := range s.requests {
		if bucket > newest {
			newest = bucket
		}
	}

	buckets := make([]int64, 0, len(s.requests))
	for bucket := range s.requests {
		if bucket < newest {
			buckets = append(buckets, bucket)
		}
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i] < buckets[j] })

	points := make([]Point, 0, len(buckets))
	for _, bucket := range buckets {
		points = append(points, Point{
			T: float64(bucket * requestBucketSeconds),
			V: float64(s.requests[bucket]) / float64(requestBucketSeconds),
		})
	}
	return points
}

// targetSeries reconstructs the intended send rate over time.
//
// The ramp starts when k6's executor does, which is after setup has loaded and
// probed the session pool -- so it is anchored to the first second that saw any
// request rather than to the moment the process was spawned. Anchoring at zero
// would draw the ramp several seconds to the left of where it really happened.
func targetSeries(target float64, until float64) []Point {
	if target <= 0 || until <= 0 {
		return nil
	}

	step := rollingStep.Seconds()
	points := make([]Point, 0, int(until/step)+1)

	for t := 0.0; t <= until; t += step {
		rate := target
		if t < rampSeconds {
			rate = target * t / rampSeconds
		}
		points = append(points, Point{T: t, V: rate})
	}
	return points
}

func (s *progressState) series() []Point {
	combined := make(map[int64]float64, len(s.closed)+len(s.open))
	for bucket, v := range s.closed {
		combined[bucket] = v
	}
	// The newest bucket is still filling; show it as provisional rather than
	// withholding it, so the chart tracks the present rather than lagging a
	// full bucket behind.
	for bucket, values := range s.open {
		combined[bucket] = percentile(values, 95)
	}

	buckets := make([]int64, 0, len(combined))
	for bucket := range combined {
		buckets = append(buckets, bucket)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i] < buckets[j] })

	points := make([]Point, 0, len(buckets))
	for _, bucket := range buckets {
		points = append(points, Point{T: float64(bucket * bucketSeconds), V: combined[bucket]})
	}
	return points
}

// cpuSeries reads the whole server sampler file, which is one row every few
// seconds and therefore small enough not to bother tracking an offset for.
func cpuSeries(path string, start int64) []Point {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var points []Point
	for i, line := range strings.Split(string(data), "\n") {
		if i == 0 || strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 2 {
			continue
		}
		at, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		cpu, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			continue
		}
		points = append(points, Point{T: float64(at - start), V: cpu})
	}
	return points
}

// percentile matches the linear-interpolated definition k6 and the dashboard's
// analyzer both use, so a live reading and the imported one mean the same thing.
func percentile(values []float64, pct float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if len(sorted) == 1 {
		return sorted[0]
	}

	rank := float64(len(sorted)-1) * pct / 100
	lower := int(rank)
	upper := lower + 1
	if upper > len(sorted)-1 {
		upper = len(sorted) - 1
	}
	return sorted[lower] + (sorted[upper]-sorted[lower])*(rank-float64(lower))
}

// leverFloat reads a numeric lever off a run, or 0 if it was not set.
func leverFloat(shape runShape, name string) float64 {
	raw, ok := shape.Levers[name]
	if !ok {
		return 0
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0
	}
	return parsed
}
