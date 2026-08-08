package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Server-side variants: which build of the application under test is deployed.
//
// This is the one place the service reaches beyond its own machine, and it is
// deliberately as narrow as the rest of it. A caller names a VARIANT from
// variants.json and nothing else. It cannot name an image, a git ref, a host or
// a command, so the worst a caller can do is deploy one of the builds the
// manifest already describes — which is the same authority as "start a run",
// not a new kind of authority.
//
// The command is fixed (bin/campfire-variant), it is executed directly rather
// than through a shell, and the name is checked against the manifest before it
// is passed. Two independent reasons a name cannot become an argument to
// anything else.
const variantsFile = "variants.json"

// Entries in variants.json whose keys begin with this are documentation or
// shared configuration rather than variants.
const variantCommentPrefix = "_"

type Variant struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Env         map[string]string `json:"env,omitempty"`
}

// VariantState is what a switch is doing right now.
//
// A switch redeploys a container and can take minutes when an image has to be
// built, which is far longer than an HTTP request should hold — so it runs in
// the background and this is polled, exactly like a run.
type VariantState struct {
	State  string `json:"state"` // "idle" | "switching" | "failed"
	Target string `json:"target,omitempty"`
	Error  string `json:"error,omitempty"`

	// What the switch is doing right now: the last line bin/campfire-variant
	// printed. A switch is a build, a push, a redeploy and a health check, and
	// the first of those can take minutes — so "switching…" on its own leaves a
	// watcher unable to tell working from hung.
	Step string `json:"step,omitempty"`

	// When it began, so a watcher can see it is still moving, and when it
	// ended, so a page can confirm it landed rather than only stopping saying
	// anything. Both survive into the idle state that follows.
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

const (
	VariantIdle      = "idle"
	VariantSwitching = "switching"
	VariantFailed    = "failed"
)

// readVariants parses the manifest that campfire-stress keeps beside its
// scenarios. Read on demand rather than cached at startup, so adding a variant
// does not need the service restarted.
func readVariants(harnessDir string) ([]Variant, error) {
	data, err := os.ReadFile(filepath.Join(harnessDir, variantsFile))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", variantsFile, err)
	}

	// Decoded in two passes, because the entries this must skip are not shaped
	// like the ones it reads: `_comment` is an array of prose and `_common_env`
	// is a flat map. Decoding straight into the variant shape fails on those
	// before any key could be skipped, which took the whole manifest with it.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", variantsFile, err)
	}

	variants := make([]Variant, 0, len(raw))
	for name, value := range raw {
		if strings.HasPrefix(name, variantCommentPrefix) {
			continue
		}

		var entry struct {
			Description string            `json:"description"`
			Env         map[string]string `json:"env"`
		}
		if err := json.Unmarshal(value, &entry); err != nil {
			return nil, fmt.Errorf("parsing variant %q in %s: %w", name, variantsFile, err)
		}

		variants = append(variants, Variant{Name: name, Description: entry.Description, Env: entry.Env})
	}

	sort.Slice(variants, func(i, j int) bool { return variants[i].Name < variants[j].Name })
	return variants, nil
}

// knownVariant reports whether a name is one the manifest describes.
//
// This is the security boundary for switching, and it is an allowlist for the
// same reason the scenario list is: a caller chooses from a fixed set rather
// than describing what to run.
func knownVariant(harnessDir, name string) (bool, error) {
	variants, err := readVariants(harnessDir)
	if err != nil {
		return false, err
	}

	for _, v := range variants {
		if v.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// currentVariant asks what is actually deployed, rather than reporting what was
// last requested.
//
// Returned as the key/value pairs bin/campfire-variant prints, which include
// `variant=unknown` when the running image does not match what was recorded.
// That distinction has to survive: a page that showed the last requested
// variant would be confidently wrong exactly when it matters.
func currentVariant(harnessDir string) (map[string]string, error) {
	cmd := exec.Command(filepath.Join("bin", "campfire-variant"), "status")
	cmd.Dir = harnessDir

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("reading the deployed variant: %w", err)
	}

	values := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && key != "" {
			values[key] = value
		}
	}
	return values, nil
}

// VariantStatus is what a switch is doing, as a snapshot.
func (reg *Registry) VariantStatus() VariantState {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	if reg.variant.State == "" {
		return VariantState{State: VariantIdle}
	}
	return reg.variant
}

// SwitchVariant deploys a variant, in the background.
//
// Refused while a run is in flight. A switch restarts the application under
// test, so doing it mid-run does not produce a comparison — it produces one run
// that measured two different servers and cannot say which.
func (reg *Registry) SwitchVariant(name string) error {
	reg.mu.Lock()

	for _, run := range reg.runs {
		if run.Active() {
			reg.mu.Unlock()
			return ErrBusy
		}
	}

	if reg.variant.State == VariantSwitching {
		reg.mu.Unlock()
		return fmt.Errorf("a switch to %q is already in progress", reg.variant.Target)
	}

	startedAt := time.Now()
	reg.variant = VariantState{State: VariantSwitching, Target: name, StartedAt: &startedAt}
	dir := reg.harnessDir
	reg.mu.Unlock()

	go func() {
		// Executed directly, never through a shell: even before the manifest
		// check, there is no interpreter for a name to escape into.
		cmd := exec.Command(filepath.Join("bin", "campfire-variant"), "switch", name)
		cmd.Dir = dir

		// Read as it runs rather than collected at the end, so the step a
		// watcher sees is the one happening now. Both streams go to the same
		// place: the script narrates itself on stdout and the tools it drives
		// complain on stderr, and a watcher wants whichever came last.
		narrator := &phaseNarrator{record: reg.recordSwitchStep}
		cmd.Stdout = narrator
		cmd.Stderr = narrator

		err := cmd.Run()
		finishedAt := time.Now()

		reg.mu.Lock()
		defer reg.mu.Unlock()

		if err != nil {
			// The tail of the output, because a failed switch is almost always
			// a message from `once` or ssh, and "failed" with no cause is not
			// worth reporting.
			reg.variant = VariantState{
				State:      VariantFailed,
				Target:     name,
				Error:      fmt.Sprintf("%v: %s", err, narrator.tail()),
				StartedAt:  &startedAt,
				FinishedAt: &finishedAt,
			}
			return
		}

		// Idle, but remembering what just landed: a page that only stopped
		// saying "switching" would leave you guessing whether it worked.
		reg.variant = VariantState{
			State:      VariantIdle,
			Target:     name,
			StartedAt:  &startedAt,
			FinishedAt: &finishedAt,
		}
	}()

	return nil
}

// phaseNarrator turns a long-running command's output into the one line worth
// showing, and keeps the tail in case it ends badly.
//
// Shared by the variant switch and by seeding a company: both are minutes of
// work behind a single word of state, and both mark their phases the same way.
// Writes do not arrive on line boundaries, so a partial line is held back until
// the rest of it turns up rather than being reported as a step of its own.
type phaseNarrator struct {
	// Where a phase goes. A function rather than a registry, because the two
	// callers keep their step in different places — one on the variant state,
	// one on the run.
	record func(step string)

	mu        sync.Mutex
	partial   string
	collected strings.Builder
}

// How much output to keep for a failure message. A switch that fails does so in
// a sentence or two from ssh, once or docker.
const switchTailBytes = 2000

// How bin/campfire-variant marks a line as a phase of its own, as opposed to
// detail or output from something it drove. This is the contract between the
// two: the script says which of its lines are worth showing, and everything
// else is kept only in case the switch fails.
const switchPhaseMarker = "==>"

func (n *phaseNarrator) Write(p []byte) (int, error) {
	n.mu.Lock()
	n.collected.Write(p)
	n.partial += string(p)

	lines := strings.Split(n.partial, "\n")
	n.partial = lines[len(lines)-1]

	step := ""
	for _, line := range lines[:len(lines)-1] {
		// Only the script's own phase markers, never simply the last thing
		// printed. Everything a switch drives writes to these streams —
		// docker, once, and the remote login shell, which on this build host
		// greets every ssh with an error about a missing profile file. Reading
		// the last line reported that greeting as the step.
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, switchPhaseMarker) {
			continue
		}

		if phase := strings.TrimSpace(strings.TrimPrefix(trimmed, switchPhaseMarker)); phase != "" {
			step = phase
		}
	}
	n.mu.Unlock()

	if step != "" && n.record != nil {
		n.record(step)
	}
	return len(p), nil
}

func (n *phaseNarrator) tail() string {
	n.mu.Lock()
	defer n.mu.Unlock()

	out := n.collected.String()
	if len(out) > switchTailBytes {
		out = out[len(out)-switchTailBytes:]
	}
	return out
}

// recordSwitchStep updates what the switch is doing, ignoring anything that
// arrives after it has finished.
func (reg *Registry) recordSwitchStep(step string) {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	if reg.variant.State != VariantSwitching {
		return
	}
	reg.variant.Step = step
}
