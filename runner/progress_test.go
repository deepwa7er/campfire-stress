package main

import "testing"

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
