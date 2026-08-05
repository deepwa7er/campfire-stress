package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"time"
)

// Sub-second throughput, for the live chart.
//
// WHY THIS EXISTS ALONGSIDE THE CSV PARSER:
//
// k6's CSV output timestamps requests to the whole second, so a rate derived
// from it can only ever step once a second however fast the page redraws. Its
// JSON output carries microsecond timestamps, which is the only way to move a
// measurement window smoothly.
//
// WHY A ROLLING WINDOW AND NOT 33ms BUCKETS:
//
// At ~140 requests/second a 33ms bucket holds four or five requests, so its
// "rate" swings between 0 and ~300 purely from where request boundaries happen
// to fall. That is sampling noise rendered at 30fps, not information. Instead
// each point counts the requests in the preceding FULL SECOND, and that window
// is advanced in 33ms steps — so the line moves at 30fps while every point on
// it still means something.
const (
	rollingWindow = time.Second
	rollingStep   = time.Second / 30 // 30fps
)

// jsonSample is the subset of k6's JSON output this needs. k6 emits one object
// per line; everything not named here is ignored by the decoder.
type jsonSample struct {
	Type   string `json:"type"`
	Metric string `json:"metric"`
	Data   struct {
		Time  time.Time `json:"time"`
		Value float64   `json:"value"`
	} `json:"data"`
}

// rollingState accumulates the arrival time of every completed request.
//
// One float64 per request: at 140/s over a 50-second run that is ~7,000 values,
// so keeping them all costs nothing and avoids any resolution loss from
// pre-bucketing.
type rollingState struct {
	offset int64 // bytes of metrics.json already consumed

	// Arrival times, seconds since the run started, ascending.
	//
	// Two series because the two scenarios measure different work: a request
	// test cares about requests completed, a chat test cares about messages
	// DELIVERED -- which is the larger number, since one message posted into a
	// room of N people is one request and N deliveries.
	requests   []float64
	deliveries []float64

	// Messages actually posted, and how many people were connected at each
	// moment. Together these give what the server was REALLY asked to deliver,
	// rather than what a formula predicts it should have been asked.
	posts    []float64
	presence []Point

	// How long each delivered message took to arrive, in milliseconds.
	latencies []Point

	start     time.Time
	haveStart bool
}

func newRollingState() *rollingState {
	return &rollingState{}
}

// consume reads whatever k6 has appended since the last call.
func (r *rollingState) consume(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || info.Size() <= r.offset {
		return
	}

	if _, err := file.Seek(r.offset, io.SeekStart); err != nil {
		return
	}

	reader := bufio.NewReaderSize(file, 1<<16)
	consumed := r.offset

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			// A trailing fragment means k6 is mid-write; leave the offset before
			// it so the line is parsed whole next time rather than in halves.
			break
		}
		consumed += int64(len(line))

		var sample jsonSample
		if json.Unmarshal(line, &sample) != nil {
			continue
		}
		if sample.Type != "Point" {
			continue
		}

		isRequest := sample.Metric == "http_reqs"
		isDelivery := sample.Metric == "campfire_broadcasts_received"
		isPost := sample.Metric == "campfire_post_message"
		isPresence := sample.Metric == "vus"
		isLatency := sample.Metric == "campfire_fanout_latency"
		if !isRequest && !isDelivery && !isPost && !isPresence && !isLatency {
			continue
		}

		// The first sample of either kind defines t=0, matching the chart's
		// x-axis.
		if !r.haveStart {
			r.start = sample.Data.Time
			r.haveStart = true
		}

		at := sample.Data.Time.Sub(r.start).Seconds()
		switch {
		case isRequest:
			r.requests = append(r.requests, at)
		case isDelivery:
			r.deliveries = append(r.deliveries, at)
		case isPost:
			// One sample per message sent.
			r.posts = append(r.posts, at)
		case isPresence:
			r.presence = append(r.presence, Point{T: at, V: sample.Data.Value})
		case isLatency:
			r.latencies = append(r.latencies, Point{T: at, V: sample.Data.Value})
		}
	}

	r.offset = consumed
}

// series returns one point every 33ms, each holding the request rate over the
// preceding second.
//
// Computed with a two-pointer sweep over the sorted arrival times, so the whole
// series costs one pass regardless of how many points it contains.
func (r *rollingState) series() []Point { return rollingRate(r.requests) }

func (r *rollingState) deliverySeries() []Point { return rollingRate(r.deliveries) }

func rollingRate(arrived []float64) []Point {
	if len(arrived) == 0 {
		return nil
	}

	last := arrived[len(arrived)-1]
	window := rollingWindow.Seconds()
	step := rollingStep.Seconds()

	points := make([]Point, 0, int(last/step)+1)
	lo, hi := 0, 0

	for t := window; t <= last+step; t += step {
		// Advance hi past everything at or before t, and lo past everything
		// older than the window.
		for hi < len(arrived) && arrived[hi] <= t {
			hi++
		}
		for lo < hi && arrived[lo] < t-window {
			lo++
		}
		points = append(points, Point{T: t, V: float64(hi-lo) / window})
	}

	return points
}

// neededSeries is how many deliveries the server actually owed, second by
// second: every message posted in the window, times the number of people who
// had to receive it.
//
// This replaces a formula — people ÷ interval × people — that was wrong in two
// ways a 10-person run made obvious. It assumed posting begins the instant a
// person joins, when in fact their first message is up to an interval later, so
// the opening of every run was red before a single message existed. And at small
// numbers it drew a smooth average that discrete events cannot track: ten people
// posting every twenty seconds is one burst then two seconds of silence, never a
// steady rate. Measuring the demand instead of predicting it removes both.
func (r *rollingState) neededSeries() []Point {
	if len(r.posts) == 0 || len(r.deliveries) == 0 {
		return nil
	}

	last := r.deliveries[len(r.deliveries)-1]
	window := rollingWindow.Seconds()
	step := rollingStep.Seconds()

	points := make([]Point, 0, int(last/step)+1)
	lo, hi := 0, 0

	for t := window; t <= last+step; t += step {
		for hi < len(r.posts) && r.posts[hi] <= t {
			hi++
		}
		for lo < hi && r.posts[lo] < t-window {
			lo++
		}
		points = append(points, Point{T: t, V: float64(hi-lo) * r.peopleAt(t)})
	}

	return points
}

// peopleAt is how many were connected at that moment, from k6's own VU gauge.
func (r *rollingState) peopleAt(t float64) float64 {
	if len(r.presence) == 0 {
		return 0
	}

	value := r.presence[0].V
	for _, p := range r.presence {
		if p.T > t {
			break
		}
		value = p.V
	}
	return value
}

// latencySeries is the average time a message took to arrive, over the same
// rolling second as everything else.
//
// The MEAN rather than a percentile, and that is a cost decision worth being
// explicit about: a rolling median would need the window re-sorted at every one
// of ~1,400 steps on each poll, on the machine generating the load. A mean falls
// out of prefix sums in one pass. On the runs measured so far the two track each
// other closely (6.9s mean against 5.8s median at 200 people), but a mean is
// pulled by outliers -- so read the peak of this line as "the tail got bad
// here", not as a typical experience.
func (r *rollingState) latencySeries() []Point {
	if len(r.latencies) == 0 {
		return nil
	}

	last := r.latencies[len(r.latencies)-1].T
	window := rollingWindow.Seconds()
	step := rollingStep.Seconds()

	points := make([]Point, 0, int(last/step)+1)
	lo, hi := 0, 0
	sum := 0.0

	for t := window; t <= last+step; t += step {
		for hi < len(r.latencies) && r.latencies[hi].T <= t {
			sum += r.latencies[hi].V
			hi++
		}
		for lo < hi && r.latencies[lo].T < t-window {
			sum -= r.latencies[lo].V
			lo++
		}

		// A window containing no messages has no mean, and 0 is the worst
		// available lie about it: on a chart labelled "how long a message takes
		// to arrive", a flat line along the axis reads as "instantly" when what
		// happened is "there were none". Every chat run now opens with ten such
		// seconds while people are still joining, so this was the first thing on
		// the chart and it said the room was perfect.
		//
		// Emitting no point instead. A leading gap simply starts the line where
		// the messages start. A gap in the middle — a whole second in which
		// nothing at all was delivered — is drawn as a straight line across it,
		// which is worth knowing about; the deliveries chart shows that second
		// as the zero it really was.
		if hi == lo {
			continue
		}
		points = append(points, Point{T: t, V: sum / float64(hi-lo)})
	}

	return points
}
