package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The x-axis of the live chart is sized from this before any data arrives, and
// an under-estimate makes the frame stretch for the whole run. Enterprise runs
// were charted against chat's fixed sixty seconds while actually running for
// over three minutes, which is the case this table exists to keep fixed.
func TestScenarioDuration(t *testing.T) {
	cases := []struct {
		name     string
		scenario string
		levers   map[string]string
		want     float64
	}{
		{
			name:     "chat is a fixed join plus chat window",
			scenario: "chat",
			levers:   map[string]string{"PEOPLE": "100"},
			want:     60,
		},
		{
			name:     "enterprise uses the ramping shape, not chat's",
			scenario: "enterprise",
			levers:   map[string]string{"VUS": "500"},
			want:     165, // 30s ramp up + 2m hold + 15s ramp down
		},
		{
			name:     "enterprise honours a hold it was given",
			scenario: "enterprise",
			levers:   map[string]string{"VUS": "500", "HOLD": "5m"},
			want:     345,
		},
		{
			name:     "browsing shares the ramping shape",
			scenario: "browsing",
			levers:   map[string]string{"VUS": "50", "RAMP_UP": "10s", "RAMP_DOWN": "10s"},
			want:     140,
		},
		{
			name:     "a ramp is one ramp and hold per step, plus the way down",
			scenario: "ramp",
			levers:   map[string]string{"RAMP_STEPS": "25,50,100"},
			want:     350, // 3 x (20s + 90s) + 20s
		},
		{
			name:     "arrival is fixed in the scenario and ignores its levers",
			scenario: "arrival",
			levers:   map[string]string{"ARRIVAL_RATE": "50", "ARRIVAL_DURATION": "10m"},
			want:     50,
		},
		{
			name:     "an unparseable duration falls back to the default",
			scenario: "enterprise",
			levers:   map[string]string{"HOLD": "banana"},
			want:     165,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := scenarioDuration(runShape{Scenario: c.scenario, Levers: c.levers})
			if got != c.want {
				t.Errorf("scenarioDuration(%s, %v) = %v, want %v", c.scenario, c.levers, got, c.want)
			}
		})
	}
}

const metricsHeader = "metric_name,timestamp,metric_value,check,error,error_code," +
	"expected_response,group,method,name,proto,scenario,service,status,subproto," +
	"tls_version,url,extra_tags,metadata"

// Requests the harness sent, and how many the application never answered.
//
// Counted while the run is going so its page can say from the first second
// whether the server is still there: an unanswered request is not a slow
// request. The dashboard recomputes both from the same file afterwards, so the
// two must agree — including on which statuses count.
func TestCountingRequestsAndUnansweredOnes(t *testing.T) {
	rows := []string{
		metricsHeader,
		// Answered: the application received it, ran, and decided something.
		`http_reqs,1700000000,1,,,,true,,GET,room,,,,200,,,,endpoint=room,`,
		`http_reqs,1700000000,1,,,,,,GET,room,,,,404,,,,endpoint=room,`,
		`http_reqs,1700000001,1,,,,,,GET,room,,,,500,,,,endpoint=room,`,
		// Never answered: no response at all, and the three a proxy invents.
		`http_reqs,1700000001,1,,,,,,GET,room,,,,0,,,,endpoint=room,`,
		`http_reqs,1700000002,1,,,,,,GET,room,,,,502,,,,endpoint=room,`,
		`http_reqs,1700000002,1,,,,,,GET,room,,,,503,,,,endpoint=room,`,
		`http_reqs,1700000003,1,,,,,,GET,room,,,,504,,,,endpoint=room,`,
		// A failure whose error field contains commas — which is why the status
		// is read with a CSV parser rather than by splitting on them. Splitting
		// would land on the wrong field and miss this outage entirely.
		`http_reqs,1700000003,1,,"dial tcp 10.0.0.1:80: connect: refused, giving up",,,,GET,room,,,,0,,,,endpoint=room,`,
		// Not a request at all.
		`vus,1700000003,50,,,,,,,,,,,,,,,,`,
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "metrics.csv")
	if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	state := newProgressState()
	state.consume(path, 1700000000)

	if state.completed != 8 {
		t.Errorf("completed = %d, want 8", state.completed)
	}
	if state.unanswered != 5 {
		t.Errorf("unanswered = %d, want 5 (0, 502, 503, 504, and the one whose error holds commas)", state.unanswered)
	}
}

// The accumulator reads only what has been appended since the last poll, so the
// header is seen once and the counts have to survive across reads.
func TestCountsAccumulateAcrossPolls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metrics.csv")

	first := metricsHeader + "\n" + `http_reqs,1700000000,1,,,,,,GET,room,,,,200,,,,endpoint=room,` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o644); err != nil {
		t.Fatal(err)
	}

	state := newProgressState()
	state.consume(path, 1700000000)

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`http_reqs,1700000001,1,,,,,,GET,room,,,,504,,,,endpoint=room,` + "\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()

	state.consume(path, 1700000000)

	if state.completed != 2 || state.unanswered != 1 {
		t.Errorf("completed=%d unanswered=%d, want 2 and 1", state.completed, state.unanswered)
	}
}
