package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir(), PublishCmd: "bin/publish"})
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
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir(), PublishCmd: "bin/publish"})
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
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir(), PublishCmd: "bin/publish"})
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
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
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
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir(), PublishCmd: "bin/publish"})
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

// The number asked for IS the company under the seeded model: every employee is
// online, so a run needs exactly that many identities to exist.
func TestCompanySizeIsTheLargestPopulationLever(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want int
	}{
		{"the spread scenarios name it VUS", map[string]string{"VUS": "300"}, 300},
		{"the hot room names it PEOPLE", map[string]string{"PEOPLE": "200"}, 200},
		{"identities cannot be fewer than employees", map[string]string{"VUS": "300", "USER_POOL": "500"}, 500},
		{"a scenario naming none needs no company", map[string]string{"HOLD": "2m"}, 0},
		{"a lever that is not a number is not a size", map[string]string{"VUS": "lots"}, 0},
	}

	for _, c := range cases {
		if got := companySize(c.env); got != c.want {
			t.Errorf("%s: companySize(%v) = %d, want %d", c.name, c.env, got, c.want)
		}
	}
}

// A database with no marker is a database with no company: that is what a seed
// that died halfway leaves, and it must read as "wrong size" rather than as the
// size it was aiming for.
func TestAnUnseededDatabaseReportsNoCompany(t *testing.T) {
	dir := t.TempDir()
	writeFakeSeedScript(t, dir, "")

	reg := NewRegistry(RegistryOptions{HarnessDir: dir})
	got, err := reg.seededCompany()
	if err != nil {
		t.Fatalf("seededCompany: %v", err)
	}
	if got != 0 {
		t.Errorf("seededCompany = %d, want 0", got)
	}
}

func TestASeededDatabaseReportsItsSize(t *testing.T) {
	dir := t.TempDir()
	writeFakeSeedScript(t, dir, `{"employees": 300, "all_hands_room_id": 12}`)

	reg := NewRegistry(RegistryOptions{HarnessDir: dir})
	got, err := reg.seededCompany()
	if err != nil {
		t.Fatalf("seededCompany: %v", err)
	}
	if got != 300 {
		t.Errorf("seededCompany = %d, want 300", got)
	}
}

// Seeding holds the machine exactly as running does: the database is being
// rebuilt underneath the application, so a second run or a variant switch
// starting then would measure something that is still being built.
func TestSeedingIsBusy(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.runs["20260101-000000"] = &Run{ID: "20260101-000000", State: StateSeeding}

	if _, err := reg.Start(StartRequest{Scenario: "chat", Levers: map[string]string{"PEOPLE": "10"}}); !errors.Is(err, ErrBusy) {
		t.Errorf("Start during seeding = %v, want ErrBusy", err)
	}
	if err := reg.SwitchVariant("stock"); !errors.Is(err, ErrBusy) {
		t.Errorf("SwitchVariant during seeding = %v, want ErrBusy", err)
	}
	if reg.Active() == nil {
		t.Error("a seeding run must count as the active run")
	}
}

// Which box generated the load is part of the result, not a detail of the
// service: a wired desktop on the target's own LAN and a laptop on Wi-Fi are
// different experiments. The name has to reach bin/run.sh, because that is what
// writes run-config.txt — the record the dashboard imports.
func TestTheMachineNameReachesTheRunScript(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.txt")
	writeFakeRunScript(t, dir, envPath)

	reg := NewRegistry(RegistryOptions{HarnessDir: dir, Machine: "desktop"})

	run := &Run{
		ID:         "20260101-000000",
		State:      StateRunning,
		ResultsDir: ".",
		LogPath:    filepath.Join(dir, "runner.log"),
		Machine:    reg.Machine(),
	}
	reg.runs[run.ID] = run

	if err := reg.launch(run, "scenarios/chat.js", map[string]string{"PEOPLE": "10"}); err != nil {
		t.Fatalf("launch: %v", err)
	}

	waitFor(t, func() bool { return !reg.mustGet(t, run.ID).Active() })

	recorded, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("the fake run.sh recorded nothing: %v", err)
	}
	if got := strings.TrimSpace(string(recorded)); got != "desktop" {
		t.Errorf("GENERATOR_MACHINE reached run.sh as %q, want %q", got, "desktop")
	}
}

// A runner with no name must not pass an empty one: bin/run.sh falls back to the
// hostname, and it can only do that if the variable is absent rather than blank.
func TestAnUnnamedRunnerPassesNoMachineAtAll(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "env.txt")
	writeFakeRunScript(t, dir, envPath)

	reg := NewRegistry(RegistryOptions{HarnessDir: dir})

	run := &Run{
		ID:         "20260101-000001",
		State:      StateRunning,
		ResultsDir: ".",
		LogPath:    filepath.Join(dir, "runner.log"),
	}
	reg.runs[run.ID] = run

	if err := reg.launch(run, "scenarios/chat.js", nil); err != nil {
		t.Fatalf("launch: %v", err)
	}

	waitFor(t, func() bool { return !reg.mustGet(t, run.ID).Active() })

	recorded, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("the fake run.sh recorded nothing: %v", err)
	}
	if got := strings.TrimSpace(string(recorded)); got != "<unset>" {
		t.Errorf("GENERATOR_MACHINE = %q, want it unset so run.sh can fall back", got)
	}
}

// writeFakeRunScript stands in for bin/run.sh, recording the machine name it was
// given so a test can check the variable actually arrived.
func writeFakeRunScript(t *testing.T, dir, envPath string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"${GENERATOR_MACHINE-<unset>}\" > %q\n", envPath)
	if err := os.WriteFile(filepath.Join(dir, "bin", "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (reg *Registry) mustGet(t *testing.T, id string) *Run {
	t.Helper()

	run, ok := reg.Get(id)
	if !ok {
		t.Fatalf("no run %s", id)
	}
	return run
}

// waitFor polls until the condition holds, since launch() hands the process to a
// goroutine and returns immediately.
func waitFor(t *testing.T, done func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the run to finish")
}

// writeFakeSeedScript stands in for bin/seed-company.sh, which needs a machine.
func writeFakeSeedScript(t *testing.T, dir, checkOutput string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s'\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "seed-company.sh"),
		[]byte(fmt.Sprintf(script, checkOutput)), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A company's two halves live in different places: the rooms are in the
// database on the machine under test, the identities are in a file on this one.
// A marker saying 300 beside a session pool of 100 is not a 300-person company,
// and k6 would not complain — it would run three virtual users per employee and
// report the number that was asked for. That is how a 2,000-employee run came
// to measure 1,000 people used twice each.
func TestARunNeedsAnIdentityPerEmployee(t *testing.T) {
	dir := t.TempDir()
	writeSessionPool(t, dir, 100)

	reg := NewRegistry(RegistryOptions{HarnessDir: dir})
	err := reg.checkIdentities(&Run{ID: "20260101-000000", Employees: 300})

	if err == nil {
		t.Fatal("expected a run of 300 against 100 identities to be refused")
	}
	if !strings.Contains(err.Error(), "100") || !strings.Contains(err.Error(), "300") {
		t.Errorf("error should name both numbers, got: %v", err)
	}
}

func TestEnoughIdentitiesIsFine(t *testing.T) {
	dir := t.TempDir()
	writeSessionPool(t, dir, 300)

	reg := NewRegistry(RegistryOptions{HarnessDir: dir})
	if err := reg.checkIdentities(&Run{ID: "20260101-000001", Employees: 300}); err != nil {
		t.Errorf("300 identities for 300 employees should pass, got: %v", err)
	}
}

// smoke asks for no company, so it needs no identities and must not be blocked
// by a session pool that happens to be small or missing.
func TestAScenarioWithNoCompanyNeedsNoIdentities(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})

	if err := reg.checkIdentities(&Run{ID: "20260101-000002", Employees: 0}); err != nil {
		t.Errorf("a run with no company should not need a session pool, got: %v", err)
	}
}

func writeSessionPool(t *testing.T, dir string, count int) {
	t.Helper()

	sessions := make([]map[string]any, count)
	for i := range sessions {
		sessions[i] = map[string]any{"user_id": i + 1, "cookie": "x"}
	}
	body, err := json.Marshal(sessions)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}
