package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A finished run's progress payload, written beside its raw results.
//
// WHY IT EXISTS:
//
// The dashboard draws two charts while a run is in flight -- how long a message
// takes to arrive, and deliveries against demand -- and both are computed here,
// from k6's JSON output, into a payload that until now only ever lived in this
// process's memory. So the dashboard's page for a *finished* run could not draw
// them, and showed something else entirely: the same run looked like two
// different runs depending on which page you arrived by.
//
// Writing the final payload to disk is what closes that. The historical page is
// then drawn from the SAME numbers by the SAME code as the live one, rather
// than from a second implementation of this arithmetic that would have to stay
// in agreement with it.
const progressFile = "progress.json"

// The layout of a results directory's name, which is also the run's start time
// to the second: bin/run.sh stamps the directory when it begins, and the runner
// service hands it the stamp so both agree.
const stampLayout = "20060102-150405"

// writeProgress computes a finished run's final payload and writes it into its
// results directory.
//
// Recomputed from the complete files rather than serialised straight out of the
// live accumulators, which have only read as far as the last poll and are
// therefore missing whatever k6 flushed after it. Reading the run's output once
// more costs a few seconds on a machine that has just stopped generating load.
func writeProgress(dir string, shape runShape) error {
	payload := computeProgress(dir, shape, newProgressState(), newRollingState())

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding progress: %w", err)
	}

	// Written to a temporary file and renamed, because the dashboard reads this
	// the moment publishing starts: a reader that arrived mid-write would
	// otherwise parse half a document.
	tmp := filepath.Join(dir, progressFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, progressFile))
}

// rebuildProgress regenerates the payload for runs already on disk: the named
// results directories, or every one of them when none are named.
//
// Runs that finished before this file existed have no charts on the dashboard's
// historical page until this has been run once. It is also the way to refresh
// runs after the arithmetic in rolling.go changes, which is otherwise only
// picked up by runs that happen afterwards.
//
// Rebuilding is deterministic -- the same directory always produces the same
// payload -- so an existing file is simply overwritten.
func rebuildProgress(harnessDir string, dirs []string) error {
	if len(dirs) == 0 {
		var err error
		if dirs, err = runDirectories(harnessDir); err != nil {
			return err
		}
	}

	rebuilt, skipped := 0, 0

	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(harnessDir, dir)
		}
		name := filepath.Base(dir)

		// k6's JSON output is the only source of sub-second arrival times, and
		// therefore of every series on these charts. A run without it cannot be
		// rebuilt at all, so say so rather than write an empty payload that
		// would render as a run in which nothing happened.
		if _, err := os.Stat(filepath.Join(dir, "metrics.json")); err != nil {
			log.Printf("%s: no metrics.json — cannot rebuild", name)
			skipped++
			continue
		}

		shape, err := shapeFromConfig(dir)
		if err != nil {
			log.Printf("%s: %v", name, err)
			skipped++
			continue
		}

		if err := writeProgress(dir, shape); err != nil {
			log.Printf("%s: %v", name, err)
			skipped++
			continue
		}

		log.Printf("%s: wrote %s", name, progressFile)
		rebuilt++
	}

	log.Printf("rebuilt %d run(s), skipped %d", rebuilt, skipped)
	return nil
}

// runDirectories lists every results directory under the harness.
func runDirectories(harnessDir string) ([]string, error) {
	root := filepath.Join(harnessDir, "results")

	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", root, err)
	}

	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	return dirs, nil
}

// readRunConfig parses the key=value file bin/run.sh writes beside a run's
// results, which is the run's own record of what produced it.
func readRunConfig(dir string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "run-config.txt"))
	if err != nil {
		return nil, fmt.Errorf("reading run-config.txt: %w", err)
	}

	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && key != "" && value != "" {
			values[key] = value
		}
	}
	return values, nil
}

// serverFromConfig is what a run recorded about the server it measures, read
// back from its own results directory.
//
// Reported while the run is still going so its page can say what it is
// measuring from the first second, rather than only once the results have been
// imported somewhere else. It is the same record the dashboard will later
// store, read from the same file, so the live page and the finished one cannot
// disagree about it.
//
// Absent rather than guessed when the file has not been written yet — bin/run.sh
// writes it within a second of starting — or when the run predates the harness
// recording it at all.
func serverFromConfig(dir string) map[string]string {
	values, err := readRunConfig(dir)
	if err != nil {
		return nil
	}

	server := map[string]string{}
	for _, key := range []string{"variant", "server_image", "server_digest", "server_env"} {
		if value := values[key]; value != "" {
			server[key] = value
		}
	}

	if len(server) == 0 {
		return nil
	}
	return server
}

// shapeFromConfig recovers a finished run's shape from the run-config.txt that
// bin/run.sh wrote beside its results.
//
// This is what makes a rebuild possible for runs this process never saw. The
// registry is in memory and forgets everything when the service restarts, but
// the directory records the scenario, every lever that was set, and the stamp
// that names it -- which is the start time to the second, since the stamp is
// taken when the run begins.
func shapeFromConfig(dir string) (runShape, error) {
	values, err := readRunConfig(dir)
	if err != nil {
		return runShape{}, err
	}

	shape := runShape{Levers: map[string]string{}}

	for key, value := range values {
		switch key {
		case "stamp":
			// Local time, because that is what bin/run.sh's `date` and the
			// runner's own time.Now() both formatted it in.
			at, err := time.ParseInLocation(stampLayout, value, time.Local)
			if err != nil {
				return runShape{}, fmt.Errorf("stamp %q is not a run timestamp: %w", value, err)
			}
			shape.StartedAt = at

		case "scenario":
			// Recorded as a path (scenarios/chat.js); the shape is chosen by the
			// bare name, the same one the API accepts.
			shape.Scenario = strings.TrimSuffix(filepath.Base(value), ".js")

		case "target", "generator", "k6", "variant", "server_image", "server_digest", "server_env":
			// Provenance rather than configuration: they say what was measured
			// and with what, and neither changes the shape of the run. Without
			// this the server keys would be collected as levers — harmless,
			// since nothing looks up a lever by those names, but a lie about
			// what the run was asked to do.

		default:
			// bin/run.sh writes every lever it knows about, marking the ones
			// left alone. Recording those as if they had been set would make a
			// default look like a choice.
			if value == "<config default>" {
				continue
			}
			shape.Levers[key] = value
		}
	}

	if shape.Scenario == "" {
		return runShape{}, fmt.Errorf("run-config.txt names no scenario")
	}
	if shape.StartedAt.IsZero() {
		return runShape{}, fmt.Errorf("run-config.txt has no stamp")
	}

	return shape, nil
}
