package main

import (
	"fmt"
	"sort"
	"strconv"
)

// Everything a caller is allowed to influence about a run.
//
// This is an allowlist, deliberately, and it is the security boundary of the
// whole service. The runner executes a load test on the machine it runs on; if
// callers could name the command, or inject arbitrary environment, this would be
// a remote shell with extra steps. Instead the command is fixed (bin/run.sh),
// the scenario must be one of a known set, and every lever is parsed into a
// number and re-serialised — a value that does not parse never reaches the
// process.

// Scenarios that may be launched. A path outside this set is rejected rather
// than passed through, so no caller can point the runner at another script.
var allowedScenarios = map[string]string{
	"smoke":      "scenarios/smoke.js",
	"browsing":   "scenarios/browsing.js",
	"ramp":       "scenarios/ramp.js",
	"arrival":    "scenarios/arrival.js",
	"chat":       "scenarios/chat.js",
	"enterprise": "scenarios/enterprise.js",
}

// Numeric levers, with the bounds that make a run meaningful.
//
// The upper bounds are not arbitrary: this machine is the load generator, and a
// request for 100,000 VUs would exhaust it and measure the harness rather than
// Campfire. Bounds keep a mistyped field from producing a confidently wrong run.
var numericLevers = map[string]struct {
	min, max int
}{
	"VUS":             {1, 2000},
	"USER_POOL":       {1, 10000},
	"SESSION_SECONDS": {5, 3600},
	"ARRIVAL_RATE":    {1, 2000},
	"PEOPLE":          {1, 2000},
	"SUBSCRIBERS":     {0, 2000},
	"ROOM_SIZE":       {1, 10000},
	"HOT_ROOM_ID":     {1, 100000},
	"THINK_MIN_MS":    {0, 60000},
	"THINK_MAX_MS":    {0, 120000},
	"W_READ_HISTORY":  {0, 100},
	"W_SWITCH_ROOM":   {0, 100},
	"W_POST_MESSAGE":  {0, 100},
	"W_IDLE":          {0, 100},
}

// Levers that are durations, e.g. "90s" or "3m". Validated by shape rather than
// range so k6 remains the authority on what it accepts.
var durationLevers = map[string]bool{
	"RAMP_UP":          true,
	"HOLD":             true,
	"RAMP_DOWN":        true,
	"STEP_HOLD":        true,
	"STEP_RAMP":        true,
	"ARRIVAL_DURATION": true,
}

// Levers whose value is a comma-separated list of positive integers.
var listLevers = map[string]bool{
	"RAMP_STEPS": true,
}

// Levers that are a fraction between 0 and 1.
var fractionLevers = map[string]bool{
	"HOT_ROOM_SHARE": true,
}

// StartRequest is the JSON body accepted by POST /runs.
type StartRequest struct {
	Scenario string            `json:"scenario"`
	Levers   map[string]string `json:"levers"`
	Note     string            `json:"note"`
}

// resolve validates the request and returns the scenario path plus the
// environment to hand the run. It never returns partially-validated output: any
// bad lever fails the whole request, because a run that silently dropped a
// setting would be attributed to the wrong configuration.
func (r StartRequest) resolve() (scenarioPath string, env map[string]string, err error) {
	path, ok := allowedScenarios[r.Scenario]
	if !ok {
		return "", nil, fmt.Errorf("unknown scenario %q (allowed: %s)", r.Scenario, allowedScenarioNames())
	}

	env = map[string]string{}

	for key, raw := range r.Levers {
		if raw == "" {
			continue // an empty field means "leave the config default alone"
		}

		// Explicit lookup rather than leaning on the zero value: a lever whose
		// legitimate maximum was 0 would otherwise fall through to "unknown".
		if bounds, isNumeric := numericLevers[key]; isNumeric {
			n, convErr := strconv.Atoi(raw)
			if convErr != nil {
				return "", nil, fmt.Errorf("%s: %q is not a whole number", key, raw)
			}
			if n < bounds.min || n > bounds.max {
				return "", nil, fmt.Errorf("%s: %d is outside %d..%d", key, n, bounds.min, bounds.max)
			}
			env[key] = strconv.Itoa(n)
			continue
		}

		switch {
		case durationLevers[key]:
			if !validDuration(raw) {
				return "", nil, fmt.Errorf("%s: %q is not a duration like 90s or 3m", key, raw)
			}
			env[key] = raw

		case fractionLevers[key]:
			f, convErr := strconv.ParseFloat(raw, 64)
			if convErr != nil || f < 0 || f > 1 {
				return "", nil, fmt.Errorf("%s: %q is not a fraction between 0 and 1", key, raw)
			}
			env[key] = strconv.FormatFloat(f, 'g', -1, 64)

		case listLevers[key]:
			cleaned, listErr := validIntList(raw)
			if listErr != nil {
				return "", nil, fmt.Errorf("%s: %v", key, listErr)
			}
			env[key] = cleaned

		default:
			return "", nil, fmt.Errorf("unknown lever %q", key)
		}
	}

	return path, env, nil
}

func allowedScenarioNames() string {
	names := make([]string, 0, len(allowedScenarios))
	for name := range allowedScenarios {
		names = append(names, name)
	}
	sort.Strings(names)
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ", "
		}
		out += n
	}
	return out
}

// validDuration accepts k6's short forms: digits followed by a unit, optionally
// repeated ("1m30s"). Anything else is refused rather than passed to k6, so a
// stray shell metacharacter cannot travel in a duration field.
func validDuration(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}

	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == 's' || c == 'm' || c == 'h':
			if digits == 0 {
				return false // a unit with no number before it
			}
			digits = 0
		default:
			return false
		}
	}
	// Must end on a unit, i.e. no trailing digits.
	return digits == 0
}

// validIntList accepts "25,50,100" and returns it normalised.
func validIntList(s string) (string, error) {
	if len(s) > 128 {
		return "", fmt.Errorf("too long")
	}

	out := ""
	start := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] != ',' {
			continue
		}
		field := s[start:i]
		start = i + 1

		if field == "" {
			return "", fmt.Errorf("empty entry in %q", s)
		}
		n, err := strconv.Atoi(field)
		if err != nil || n <= 0 {
			return "", fmt.Errorf("%q is not a positive whole number", field)
		}
		if out != "" {
			out += ","
		}
		out += strconv.Itoa(n)
	}

	if out == "" {
		return "", fmt.Errorf("no values")
	}
	return out, nil
}
