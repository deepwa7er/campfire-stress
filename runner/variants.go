package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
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
		if run.Running() {
			reg.mu.Unlock()
			return ErrBusy
		}
	}

	if reg.variant.State == VariantSwitching {
		reg.mu.Unlock()
		return fmt.Errorf("a switch to %q is already in progress", reg.variant.Target)
	}

	reg.variant = VariantState{State: VariantSwitching, Target: name}
	dir := reg.harnessDir
	reg.mu.Unlock()

	go func() {
		// Executed directly, never through a shell: even before the manifest
		// check, there is no interpreter for a name to escape into.
		cmd := exec.Command(filepath.Join("bin", "campfire-variant"), "switch", name)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()

		reg.mu.Lock()
		defer reg.mu.Unlock()

		if err != nil {
			// The tail of the output, because a failed switch is almost always
			// a message from `once` or ssh, and "failed" with no cause is not
			// worth reporting.
			tail := string(output)
			if len(tail) > 2000 {
				tail = tail[len(tail)-2000:]
			}
			reg.variant = VariantState{State: VariantFailed, Target: name, Error: fmt.Sprintf("%v: %s", err, tail)}
			return
		}

		reg.variant = VariantState{State: VariantIdle}
	}()

	return nil
}
