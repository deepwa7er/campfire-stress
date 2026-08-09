package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeManifest(t *testing.T, body string) string {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, variantsFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const manifest = `{
  "_comment": ["documentation, not a variant"],
  "_common_env": { "RAILS_ENV": "performance" },
  "tuned":   { "description": "pragmas plus both flags", "env": { "CAMPFIRE_BATCH_UNREAD": "1" } },
  "stock":   { "description": "as it ships", "env": {} }
}`

func TestReadVariantsSkipsDocumentation(t *testing.T) {
	dir := writeManifest(t, manifest)

	variants, err := readVariants(dir)
	if err != nil {
		t.Fatalf("readVariants: %v", err)
	}

	// Sorted, and neither the comment block nor the shared environment is a
	// variant a caller may deploy.
	if len(variants) != 2 || variants[0].Name != "stock" || variants[1].Name != "tuned" {
		t.Fatalf("got %+v, want stock and tuned only", variants)
	}
	if variants[1].Description != "pragmas plus both flags" {
		t.Errorf("description = %q", variants[1].Description)
	}
	if variants[1].Env["CAMPFIRE_BATCH_UNREAD"] != "1" {
		t.Errorf("env = %v", variants[1].Env)
	}
}

// The security boundary for switching. A caller names a variant from the
// manifest and nothing else, exactly as it names a scenario from the allowlist:
// nothing it sends can describe an image, a ref, a host or a command.
func TestKnownVariantIsAnAllowlist(t *testing.T) {
	dir := writeManifest(t, manifest)

	cases := map[string]bool{
		"tuned":                 true,
		"stock":                 true,
		"pragmas":               false, // plausible, but not in this manifest
		"_common_env":           false, // shared configuration is not deployable
		"_comment":              false,
		"":                      false,
		"tuned; rm -rf /":       false,
		"../../etc/passwd":      false,
		"$(whoami)":             false,
		"ghcr.io/basecamp/once": false,
		"variant/perf-pragma":   false,
		"tuned\nstock":          false,
		"TUNED":                 false, // names are matched exactly
		"tuned ":                false,
	}

	for name, want := range cases {
		got, err := knownVariant(dir, name)
		if err != nil {
			t.Fatalf("knownVariant(%q): %v", name, err)
		}
		if got != want {
			t.Errorf("knownVariant(%q) = %v, want %v", name, got, want)
		}
	}
}

// The manifest this service actually reads, not a fixture shaped like it.
//
// The fixture caught the bug that made this necessary: the real file documents
// itself with a `_comment` array and shares configuration through a
// `_common_env` map, and neither is shaped like a variant. Decoding straight
// into the variant shape failed on those before any key could be skipped, so
// every variant went missing together.
func TestTheRepositoryManifestParses(t *testing.T) {
	variants, err := readVariants("..")
	if err != nil {
		t.Fatalf("the repository's %s does not parse: %v", variantsFile, err)
	}

	found := map[string]bool{}
	for _, v := range variants {
		found[v.Name] = true
		if v.Description == "" {
			t.Errorf("variant %q has no description; the UI lists it by that", v.Name)
		}
	}

	for _, want := range []string{"stock", "pragmas", "tuned"} {
		if !found[want] {
			t.Errorf("variant %q is missing from %s", want, variantsFile)
		}
	}
	if found["_common_env"] || found["_comment"] {
		t.Error("documentation and shared configuration must not be deployable")
	}
}

func TestReadVariantsReportsABrokenManifest(t *testing.T) {
	dir := writeManifest(t, `{"tuned": `)

	// Refused rather than treated as an empty set: an empty list would read as
	// "there are no variants" when what happened is "the manifest is broken".
	if _, err := readVariants(dir); err == nil {
		t.Error("expected an error for a malformed manifest, got none")
	}

	if _, err := readVariants(t.TempDir()); err == nil {
		t.Error("expected an error when there is no manifest at all, got none")
	}
}

// A switch restarts the application under test. Doing that while a run is
// measuring it does not produce a comparison; it produces one run that measured
// two different servers and cannot say which.
func TestSwitchIsRefusedWhileARunIsActive(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.runs["20260101-000000"] = &Run{ID: "20260101-000000", State: StateRunning}

	if err := reg.SwitchVariant("stock"); !errors.Is(err, ErrBusy) {
		t.Fatalf("SwitchVariant during a run = %v, want ErrBusy", err)
	}

	// And the refusal must not have left a switch recorded as under way.
	if got := reg.VariantStatus(); got.State != VariantIdle {
		t.Errorf("state = %q, want %q", got.State, VariantIdle)
	}
}

// The mirror of the rule above: a run started mid-switch would measure a
// container that is restarting underneath it.
func TestStartIsRefusedWhileSwitching(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantSwitching, Target: "tuned"}

	_, err := reg.Start(StartRequest{Scenario: "chat", Levers: map[string]string{"PEOPLE": "10"}})

	// Identified by sentinel rather than by message, because a temp harness
	// directory has no bin/run.sh either: without this the test would pass on
	// the wrong error. The sentinel is also what maps this to a 409 rather than
	// a 422 — the request was fine, the moment was not.
	if !errors.Is(err, ErrSwitching) {
		t.Fatalf("Start during a switch = %v, want ErrSwitching", err)
	}
	if !strings.Contains(err.Error(), "tuned") {
		t.Errorf("error = %v, want it to name the variant being switched to", err)
	}
}

func TestSwitchIsRefusedWhileAnotherSwitchRuns(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantSwitching, Target: "tuned"}

	if err := reg.SwitchVariant("stock"); err == nil {
		t.Fatal("expected a refusal, got none")
	}

	// The one already running must not have been replaced by the one refused.
	if got := reg.VariantStatus(); got.Target != "tuned" {
		t.Errorf("target = %q, want tuned", got.Target)
	}
}

// What a switch is doing, while it is doing it. A switch is a build, a push, a
// redeploy and a health check, and the build alone can take minutes — so
// "switching…" on its own leaves a watcher unable to tell working from hung.
func TestASwitchReportsWhatItIsDoing(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantSwitching, Target: "tuned"}
	narrator := &phaseNarrator{record: reg.recordSwitchStep}

	narrator.Write([]byte("==> switching 100.100.110.47 to 'tuned'\n" +
		"==> building the image from 6d2cf0a (a few minutes)\n"))

	if got := reg.VariantStatus().Step; got != "building the image from 6d2cf0a (a few minutes)" {
		t.Errorf("step = %q, want the build line", got)
	}

	// Output does not arrive on line boundaries. Half a line is not a step.
	narrator.Write([]byte("==> deploy"))
	if got := reg.VariantStatus().Step; got != "building the image from 6d2cf0a (a few minutes)" {
		t.Errorf("step = %q; a partial line must not be reported", got)
	}

	narrator.Write([]byte("ing localhost:5000/campfire:6d2cf0a\n"))
	if got := reg.VariantStatus().Step; got != "deploying localhost:5000/campfire:6d2cf0a" {
		t.Errorf("step = %q, want the line completed by the second write", got)
	}
}

// The last thing a finished switch printed is not what is happening now.
func TestStepsAreIgnoredOnceTheSwitchIsOver(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantIdle, Target: "tuned"}

	(&phaseNarrator{record: reg.recordSwitchStep}).Write([]byte("==> now running:\n"))

	if got := reg.VariantStatus().Step; got != "" {
		t.Errorf("step = %q, want none once the switch is idle", got)
	}
}

// A failure is almost always a sentence from ssh, once or docker, and "failed"
// with no cause is not worth reporting.
func TestTheOutputIsKeptForAFailureMessage(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantSwitching}
	narrator := &phaseNarrator{record: reg.recordSwitchStep}

	narrator.Write([]byte("==> deploying\nError: hostname already in use\n"))

	if !strings.Contains(narrator.tail(), "hostname already in use") {
		t.Errorf("tail = %q, want the error in it", narrator.tail())
	}
}

// Everything a switch drives writes to these streams: docker, once, and the
// remote login shell — which on the build host greets every ssh with an error
// about a missing profile file. Taking simply the last line reported that
// greeting as the step, which is how this was found.
func TestOnlyTheScriptsOwnPhasesBecomeSteps(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HarnessDir: t.TempDir()})
	reg.variant = VariantState{State: VariantSwitching, Target: "tuned"}
	narrator := &phaseNarrator{record: reg.recordSwitchStep}

	narrator.Write([]byte("==> deploying localhost:5000/campfire:6d2cf0a\n"))
	narrator.Write([]byte("source: Error encountered while sourcing file \"~/.deno/env.fish\"\n"))
	narrator.Write([]byte("source: No such file or directory\n"))
	narrator.Write([]byte("Updating 100.100.110.47: done\n"))

	if got := reg.VariantStatus().Step; got != "deploying localhost:5000/campfire:6d2cf0a" {
		t.Errorf("step = %q, want the last phase the script announced", got)
	}

	// Noise still belongs in the failure message, where it may be the cause.
	if !strings.Contains(narrator.tail(), "No such file or directory") {
		t.Error("output that is not a phase must still be kept for a failure")
	}
}
