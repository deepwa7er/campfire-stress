package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// A real *exec.ExitError with the code we want, since one cannot be built by
// hand portably.
func exitError(t *testing.T, code int) error {
	t.Helper()

	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	if err == nil {
		t.Fatalf("expected exit %d to produce an error", code)
	}
	return err
}

// k6 ends a run with 99 when its thresholds were crossed. The run completed and
// every number it produced is good — so this must publish like any other, and
// must be distinguishable from a run that broke. A dashboard that only sees the
// process state calls the most interesting run of the day "failed".
func TestThresholdBreachIsAResultRatherThanABrokenRun(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "bin/publish")
	run := &Run{ID: "20260101-000000", State: StateRunning}
	reg.runs[run.ID] = run

	_, _, publish := reg.finish(run, exitError(t, k6ThresholdExitCode))

	if !publish {
		t.Error("a threshold breach produced real results; they must still be published")
	}
	if !run.ThresholdBreach {
		t.Error("the breach must be reported as its own fact, not left to the exit status")
	}
	if run.State != StateFailed {
		t.Errorf("state = %q; the process did exit non-zero", run.State)
	}
}

func TestAnOrdinaryFailureIsNotAThresholdBreach(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "bin/publish")
	run := &Run{ID: "20260101-000001", State: StateRunning}
	reg.runs[run.ID] = run

	reg.finish(run, exitError(t, 1))

	if run.ThresholdBreach {
		t.Error("exit 1 is a broken run, not crossed thresholds")
	}
}

// The window this exists to close: between a run finishing and its publish
// starting there is real work — the final progress payload is computed from
// k6's whole output — and a watcher that saw an empty publish state during it
// stopped waiting and offered to publish results that were already on their way.
func TestResultsOnTheirWayAreMarkedPending(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "bin/publish")
	run := &Run{ID: "20260101-000002", State: StateRunning}
	reg.runs[run.ID] = run

	reg.finish(run, nil)

	if run.State != StateSucceeded {
		t.Errorf("state = %q, want %q", run.State, StateSucceeded)
	}
	if run.PublishState != "pending" {
		t.Errorf("publish_state = %q, want pending", run.PublishState)
	}
}

// With no publish command there is nothing coming, and a caller must be free to
// ask for it by hand rather than waiting on something that will never happen.
func TestNothingIsPendingWithoutAPublishCommand(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "")
	run := &Run{ID: "20260101-000003", State: StateRunning}
	reg.runs[run.ID] = run

	reg.finish(run, nil)

	if run.PublishState != "" {
		t.Errorf("publish_state = %q, want empty", run.PublishState)
	}
}

// A cancelled run is not a result. Nothing publishes it, so nothing may claim
// results are coming.
func TestACancelledRunPublishesNothing(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "bin/publish")
	run := &Run{ID: "20260101-000004", State: StateCanceled}
	reg.runs[run.ID] = run

	_, _, publish := reg.finish(run, exitError(t, 1))

	if publish {
		t.Error("a cancelled run must not publish")
	}
	if run.PublishState != "" {
		t.Errorf("publish_state = %q, want empty", run.PublishState)
	}
}

// The field the dashboard reads by name. A struct tag is easy to get wrong and
// impossible to notice: the page would simply never mention the breach again.
func TestThresholdBreachIsSerialisedForTheDashboard(t *testing.T) {
	body, err := json.Marshal(&Run{ID: "20260101-000005", ThresholdBreach: true})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), `"threshold_breach":true`) {
		t.Errorf("run JSON = %s, want it to carry threshold_breach", body)
	}
}
