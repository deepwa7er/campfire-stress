package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Rebuilding a past run's charts depends entirely on reading its configuration
// back correctly: the scenario decides the shape of the x-axis, PEOPLE decides
// which target line is drawn, and the stamp is where t=0 sits. Getting any of
// them wrong produces a chart that looks plausible and is not the run.
func TestShapeFromConfig(t *testing.T) {
	dir := t.TempDir()

	config := `stamp=20260807-115115
scenario=scenarios/enterprise.js
target=http://100.100.110.47
generator=deepwater.local
k6=k6 v2.1.0 (commit/devel, go1.26.4, darwin/arm64)
VUS=250
USER_POOL=250
HOLD=<config default>
HOT_ROOM_SHARE=0.05
PEOPLE=<config default>
`

	if err := os.WriteFile(filepath.Join(dir, "run-config.txt"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}

	shape, err := shapeFromConfig(dir)
	if err != nil {
		t.Fatalf("shapeFromConfig: %v", err)
	}

	if shape.Scenario != "enterprise" {
		t.Errorf("scenario = %q, want %q", shape.Scenario, "enterprise")
	}

	want := time.Date(2026, 8, 7, 11, 51, 15, 0, time.Local)
	if !shape.StartedAt.Equal(want) {
		t.Errorf("started at %v, want %v", shape.StartedAt, want)
	}

	// Levers only: provenance is not configuration, and a lever the run left
	// alone must not come back looking like one it was given -- PEOPLE in
	// particular decides whether the deliveries chart draws measured demand.
	for _, absent := range []string{"target", "generator", "k6", "stamp", "HOLD", "PEOPLE"} {
		if value, ok := shape.Levers[absent]; ok {
			t.Errorf("levers should not carry %q, got %q", absent, value)
		}
	}

	for key, want := range map[string]string{"VUS": "250", "USER_POOL": "250", "HOT_ROOM_SHARE": "0.05"} {
		if shape.Levers[key] != want {
			t.Errorf("lever %s = %q, want %q", key, shape.Levers[key], want)
		}
	}

	// The whole point of reading it: the duration that sizes the axis comes out
	// as the ramping shape rather than chat's fixed minute.
	if got := scenarioDuration(shape); got != 165 {
		t.Errorf("scenarioDuration = %v, want 165", got)
	}
}

func TestShapeFromConfigRejectsUnusableFiles(t *testing.T) {
	cases := map[string]string{
		"no scenario": "stamp=20260807-115115\ntarget=http://example\n",
		"no stamp":    "scenario=scenarios/chat.js\n",
		"bad stamp":   "stamp=yesterday\nscenario=scenarios/chat.js\n",
	}

	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "run-config.txt"), []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}

			// Refused rather than defaulted: a guessed scenario or start time
			// would render as a confident chart of the wrong run.
			if _, err := shapeFromConfig(dir); err == nil {
				t.Error("expected an error, got none")
			}
		})
	}
}
