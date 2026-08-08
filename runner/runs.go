package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type State string

const (
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"
)

type Run struct {
	ID         string            `json:"id"`
	Scenario   string            `json:"scenario"`
	Levers     map[string]string `json:"levers"`
	Note       string            `json:"note,omitempty"`
	State      State             `json:"state"`
	ExitCode   int               `json:"exit_code"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	ResultsDir string            `json:"results_dir"`
	LogPath    string            `json:"log_path"`
	Error      string            `json:"error,omitempty"`

	// Publishing is what carries a finished run's results to the dashboard.
	// It matters because the dashboard may not be on this machine: the results
	// are written here, so something has to push them.
	// "" | "pending" | "publishing" | "published" | "failed"
	//
	// "pending" exists so a watcher can tell "the results are coming" from
	// "nothing is going to happen unless you ask". Between a run finishing and
	// its publish starting there is real work — the final progress payload is
	// computed from k6's whole output, which is a hundred megabytes and several
	// seconds on a long run — and a page that read the empty string during that
	// window stopped waiting and offered to publish something that was already
	// on its way.
	PublishState string `json:"publish_state"`
	PublishError string `json:"publish_error,omitempty"`

	// Whether k6 ended the run because its thresholds were crossed.
	//
	// This is a RESULT, not a broken run: the run completed and every number it
	// produced is good. It is reported as its own fact because the exit status
	// alone cannot say it, and a page that only sees State would call the most
	// interesting run of the day "failed".
	ThresholdBreach bool `json:"threshold_breach,omitempty"`

	cmd *exec.Cmd

	// Live chart accumulators. Unexported so they stay out of the JSON, and
	// guarded by the registry's mutex like everything else on a Run.
	//
	// Two of them because the two outputs answer different questions: the CSV
	// gives whole-second latency percentiles, the JSON gives sub-second arrival
	// times for the smooth throughput line.
	progress *progressState
	rolling  *rollingState
}

func (r *Run) Running() bool { return r.State == StateRunning }

type Registry struct {
	mu         sync.Mutex
	runs       map[string]*Run
	order      []string
	harnessDir string
	publishCmd string

	// What a variant switch is doing, guarded by the same mutex as the runs —
	// because whether a switch may start depends on whether a run is active,
	// and the two must not be read apart. See variants.go.
	variant VariantState
}

func NewRegistry(harnessDir, publishCmd string) *Registry {
	return &Registry{
		runs:       map[string]*Run{},
		harnessDir: harnessDir,
		publishCmd: publishCmd,
	}
}

var ErrBusy = fmt.Errorf("a load test is already running")

// The application under test is being redeployed. Like ErrBusy this is a
// conflict rather than a bad request — the caller asked for something
// reasonable at a moment when it cannot be done — and a UI should render it as
// "not yet" rather than as a fault.
var ErrSwitching = fmt.Errorf("the server is being switched")

// Start launches a run.
//
// Only one may be active at a time, and that is a correctness rule rather than a
// resource one: two load tests sharing this machine as the generator, and the
// same Campfire instance as the target, would each measure the other. Results
// from overlapping runs are not merely noisy, they are meaningless.
func (reg *Registry) Start(req StartRequest) (*Run, error) {
	scenarioPath, env, err := req.resolve()
	if err != nil {
		return nil, err
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()

	for _, r := range reg.runs {
		if r.Running() {
			return nil, ErrBusy
		}
	}

	// The mirror of SwitchVariant refusing while a run is active. A run started
	// while the application under test is being redeployed would measure a
	// container that is restarting underneath it, and would report that as the
	// variant it was switching to.
	if reg.variant.State == VariantSwitching {
		return nil, fmt.Errorf("%w to %q — wait for it to finish", ErrSwitching, reg.variant.Target)
	}

	// The stamp names the results directory, and run.sh honours RUN_STAMP — so
	// the output path is known before the process starts rather than scraped
	// back out of its logs.
	stamp := time.Now().Format(stampLayout)
	resultsDir := filepath.Join("results", stamp)
	absResults := filepath.Join(reg.harnessDir, resultsDir)

	if err := os.MkdirAll(absResults, 0o755); err != nil {
		return nil, fmt.Errorf("creating results directory: %w", err)
	}

	logPath := filepath.Join(absResults, "runner.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("creating log file: %w", err)
	}

	cmd := exec.Command("bin/run.sh", scenarioPath)
	cmd.Dir = reg.harnessDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	// A fresh process group. run.sh spawns k6 AND an ssh sampler that outlives a
	// naive kill of the parent -- that exact leak happened before, leaving remote
	// samplers running for an hour. Killing the group takes the whole tree down.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Env = append(os.Environ(), "RUN_STAMP="+stamp)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("starting run.sh: %w", err)
	}

	run := &Run{
		ID:         stamp,
		Scenario:   req.Scenario,
		Levers:     env,
		Note:       req.Note,
		State:      StateRunning,
		StartedAt:  time.Now(),
		ResultsDir: resultsDir,
		LogPath:    logPath,
		cmd:        cmd,
	}

	reg.runs[run.ID] = run
	reg.order = append(reg.order, run.ID)

	go reg.wait(run, logFile)

	return run, nil
}

func (reg *Registry) wait(run *Run, logFile *os.File) {
	err := run.cmd.Wait()
	logFile.Close()

	shape, resultsDir, publish := reg.finish(run, err)
	if !publish {
		return
	}

	// Written before publishing rather than after, because publishing is what
	// imports this run into the dashboard: a payload that landed afterwards
	// would leave the run imported without its charts until something published
	// it again. Costs a few seconds re-reading k6's output, on a machine that
	// has just stopped generating load.
	if err := writeProgress(resultsDir, shape); err != nil {
		log.Printf("run %s: writing %s: %v", run.ID, progressFile, err)
	}

	reg.Publish(run.ID)
}

// finish records how the process ended, and reports whether it left results
// worth shipping to the dashboard.
func (reg *Registry) finish(run *Run, err error) (shape runShape, resultsDir string, publish bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	finished := time.Now()
	run.FinishedAt = &finished

	shape = run.shape()
	resultsDir = filepath.Join(reg.harnessDir, run.ResultsDir)

	if run.State == StateCanceled {
		// Already recorded by Cancel; a killed process always reports an error
		// and it would otherwise overwrite the more accurate state.
		return shape, resultsDir, false
	}

	if err == nil {
		run.State = StateSucceeded
		run.ExitCode = 0
		reg.markPublishPending(run)
		return shape, resultsDir, true
	}

	run.State = StateFailed

	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		run.Error = err.Error()
		return shape, resultsDir, false
	}

	run.ExitCode = exitErr.ExitCode()
	run.Error = fmt.Sprintf("exited with status %d", run.ExitCode)

	// run.sh passes k6's exit status through, and k6 uses this one to mean "the
	// run finished and your thresholds were crossed" — a legitimate result
	// rather than a broken run. Said here, where the wrapping happens, because
	// no reader of State could work it out.
	run.ThresholdBreach = run.ExitCode == k6ThresholdExitCode

	// A threshold breach still produced real results, so publish them.
	reg.markPublishPending(run)
	return shape, resultsDir, true
}

// k6 exits with this when a run completed but its thresholds were crossed.
const k6ThresholdExitCode = 99

// markPublishPending records that results are on their way, before the work
// that delays them starts.
//
// Only where publishing can actually happen: with no publish command
// configured, nothing is coming and a caller must be free to ask for it by
// hand rather than waiting forever.
func (reg *Registry) markPublishPending(run *Run) {
	if reg.publishCmd == "" {
		return
	}
	run.PublishState = "pending"
}

// Publish ships a finished run's results to the dashboard by executing the
// configured command.
//
// The command is fixed at startup (--publish-cmd) and takes the run id as its
// only argument, so nothing a caller sends can influence what is executed. It is
// run detached from the request that triggered it: publishing imports a CSV that
// can be hundreds of thousands of lines and then rsyncs a database, which is far
// longer than any HTTP call should hold.
func (reg *Registry) Publish(id string) {
	reg.mu.Lock()
	run, ok := reg.runs[id]
	if !ok || reg.publishCmd == "" || run.PublishState == "publishing" {
		reg.mu.Unlock()
		return
	}
	run.PublishState = "publishing"
	run.PublishError = ""
	cmdLine := reg.publishCmd
	dir := reg.harnessDir
	reg.mu.Unlock()

	cmd := exec.Command("/bin/sh", "-c", cmdLine+" "+id)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()

	reg.mu.Lock()
	defer reg.mu.Unlock()

	if err != nil {
		run.PublishState = "failed"
		// Keep the tail of the output: a publish failure is almost always an ssh
		// or rsync message, and hiding it would leave "failed" with no cause.
		tail := string(output)
		if len(tail) > 2000 {
			tail = tail[len(tail)-2000:]
		}
		run.PublishError = fmt.Sprintf("%v: %s", err, tail)
		return
	}

	run.PublishState = "published"
}

func (reg *Registry) Cancel(id string) error {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	run, ok := reg.runs[id]
	if !ok {
		return fmt.Errorf("no such run")
	}
	if !run.Running() {
		return fmt.Errorf("run is not running")
	}

	run.State = StateCanceled

	// Negative pid targets the whole process group -- run.sh, k6, and the ssh
	// sampler together. Killing only the parent is what orphaned samplers before.
	pgid, err := syscall.Getpgid(run.cmd.Process.Pid)
	if err != nil {
		return run.cmd.Process.Kill()
	}
	return syscall.Kill(-pgid, syscall.SIGTERM)
}

func (reg *Registry) Get(id string) (*Run, bool) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	run, ok := reg.runs[id]
	return run, ok
}

// List returns runs newest first.
func (reg *Registry) List() []*Run {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	out := make([]*Run, 0, len(reg.order))
	for i := len(reg.order) - 1; i >= 0; i-- {
		out = append(out, reg.runs[reg.order[i]])
	}
	return out
}

func (reg *Registry) Active() *Run {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	for _, r := range reg.runs {
		if r.Running() {
			return r
		}
	}
	return nil
}

// ShutdownAll terminates anything still running, so stopping the service does
// not leave a load test hammering the target with nothing supervising it.
func (reg *Registry) ShutdownAll() {
	for _, run := range reg.List() {
		if run.Running() {
			_ = reg.Cancel(run.ID)
		}
	}
}
