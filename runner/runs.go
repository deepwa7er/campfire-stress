package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type State string

const (
	// A company is being built for this run. It precedes running rather than
	// being a separate object because it is part of the run: the numbers are
	// only meaningful against the company they were measured on.
	StateSeeding   State = "seeding"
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

	// Which generator machine produced this run.
	//
	// Reported on the run itself, not just on the service, so a dashboard
	// watching a run in flight can name the machine before any results have
	// been written. Once the run finishes the same value is in its
	// run-config.txt, which is what the dashboard imports — see bin/run.sh.
	Machine string `json:"machine,omitempty"`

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

	// How many employees the company for this run has. The number asked for IS
	// the company under the seeded model, so this is also the VU count.
	Employees int `json:"employees,omitempty"`

	// What the run is doing before it is running: which phase of building its
	// company. Empty once k6 has started, because from there the state says it.
	Step string `json:"step,omitempty"`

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

// Active is "this run has the machine", which starts when its company does.
// Anything that must not happen alongside a run must not happen alongside the
// seeding either: the database is being rebuilt underneath the application.
func (r *Run) Active() bool { return r.State == StateRunning || r.State == StateSeeding }

type Registry struct {
	mu         sync.Mutex
	runs       map[string]*Run
	order      []string
	harnessDir string
	publishCmd string
	machine    string

	// What a variant switch is doing, guarded by the same mutex as the runs —
	// because whether a switch may start depends on whether a run is active,
	// and the two must not be read apart. See variants.go.
	variant VariantState
}

// RegistryOptions is what a registry needs to know about the machine it runs on.
//
// A struct rather than positional arguments because two of the three are
// optional and both are strings: `NewRegistry(dir, "", "")` at a call site says
// nothing about which empty string is the publish command and which is the
// machine.
type RegistryOptions struct {
	// The campfire-stress checkout this runner drives.
	HarnessDir string

	// Run after each finished run, to carry results to the dashboard. Empty
	// disables publishing entirely.
	PublishCmd string

	// Which generator machine this is, as the dashboard names it.
	//
	// Load can now be generated from more than one box, and a run's numbers
	// cannot be read without knowing which — a wired desktop on the same LAN as
	// the target and a laptop on Wi-Fi are different experiments. Empty falls
	// back to the machine's short hostname in bin/run.sh, so a runner started
	// without it still records something true.
	Machine string
}

func NewRegistry(opts RegistryOptions) *Registry {
	return &Registry{
		runs:       map[string]*Run{},
		harnessDir: opts.HarnessDir,
		publishCmd: opts.PublishCmd,
		machine:    opts.Machine,
	}
}

// Machine is which generator this runner is, for callers that need to say so.
func (reg *Registry) Machine() string { return reg.machine }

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

	for _, r := range reg.runs {
		if r.Active() {
			reg.mu.Unlock()
			return nil, ErrBusy
		}
	}

	// The mirror of SwitchVariant refusing while a run is active. A run started
	// while the application under test is being redeployed would measure a
	// container that is restarting underneath it, and would report that as the
	// variant it was switching to.
	if reg.variant.State == VariantSwitching {
		reg.mu.Unlock()
		return nil, fmt.Errorf("%w to %q — wait for it to finish", ErrSwitching, reg.variant.Target)
	}

	// The stamp names the results directory, and run.sh honours RUN_STAMP — so
	// the output path is known before the process starts rather than scraped
	// back out of its logs.
	stamp := time.Now().Format(stampLayout)
	resultsDir := filepath.Join("results", stamp)

	if err := os.MkdirAll(filepath.Join(reg.harnessDir, resultsDir), 0o755); err != nil {
		reg.mu.Unlock()
		return nil, fmt.Errorf("creating results directory: %w", err)
	}

	run := &Run{
		ID:         stamp,
		Scenario:   req.Scenario,
		Levers:     env,
		Note:       req.Note,
		State:      StateRunning,
		StartedAt:  time.Now(),
		ResultsDir: resultsDir,
		LogPath:    filepath.Join(reg.harnessDir, resultsDir, "runner.log"),
		Machine:    reg.machine,
	}

	// A run whose company has to be built first starts in `seeding`, and says
	// so before any of the work begins. Building it takes seconds, not the
	// instant a caller might assume, and a page that showed "running" through
	// it would be reporting a load test that had not started.
	employees := companySize(env)
	if employees > 0 {
		run.Employees = employees
		run.State = StateSeeding
	}

	reg.runs[run.ID] = run
	reg.order = append(reg.order, run.ID)
	reg.mu.Unlock()

	// Everything else happens off the request: seeding a company and running a
	// load test are minutes of work between them, and the caller needs the run
	// back now so it has something to watch.
	go reg.conduct(run, scenarioPath, env)

	return run, nil
}

// conduct takes a registered run from seeding, if it needs it, through to k6
// having finished.
func (reg *Registry) conduct(run *Run, scenarioPath string, env map[string]string) {
	if run.State == StateSeeding {
		if err := reg.seedCompany(run); err != nil {
			reg.failBeforeStarting(run, err)
			return
		}

		// Cancelled while the company was being built. Nothing has measured
		// anything, so there is no result to publish and nothing to stop.
		if reg.cancelled(run) {
			return
		}
	}

	// Checked even when seeding was skipped, because the two halves of a
	// company live in different places: the rooms are in the database on the
	// machine under test, the identities are in a file on this one. A marker
	// saying 300 with a session file holding 100 is not a 300-person company,
	// and k6 would not fail on it — it would quietly run three virtual users
	// per employee and report the number that was asked for.
	if err := reg.checkIdentities(run); err != nil {
		reg.failBeforeStarting(run, err)
		return
	}

	if err := reg.launch(run, scenarioPath, env); err != nil {
		reg.failBeforeStarting(run, fmt.Errorf("starting run.sh: %w", err))
	}
}

// checkIdentities refuses a run whose company has fewer minted sessions than it
// has employees.
func (reg *Registry) checkIdentities(run *Run) error {
	if run.Employees == 0 {
		return nil
	}

	data, err := os.ReadFile(filepath.Join(reg.harnessDir, "sessions.json"))
	if err != nil {
		return fmt.Errorf("reading the session pool: %w", err)
	}

	var sessions []json.RawMessage
	if err := json.Unmarshal(data, &sessions); err != nil {
		return fmt.Errorf("the session pool is not JSON: %w", err)
	}

	if len(sessions) < run.Employees {
		return fmt.Errorf(
			"the session pool holds %d identities but this run needs %d — "+
				"virtual users would share employees and the run would not be the company it says it is",
			len(sessions), run.Employees)
	}
	return nil
}

// seedCompany builds the company this run needs, when the one in the database
// is not it.
//
// The size is checked rather than assumed, and a database that reports no
// company at all — which is what a seed that died halfway leaves behind — is
// treated as the wrong size rather than as a maybe.
func (reg *Registry) seedCompany(run *Run) error {
	reg.recordStep(run, "checking the seeded company")

	seeded, err := reg.seededCompany()
	if err != nil {
		return fmt.Errorf("reading the seeded company: %w", err)
	}

	if seeded == run.Employees {
		reg.recordStep(run, fmt.Sprintf("a company of %d is already seeded", seeded))
		return nil
	}

	reg.recordStep(run, fmt.Sprintf("building a company of %d employees", run.Employees))

	cmd := exec.Command(filepath.Join("bin", "seed-company.sh"), "--employees", strconv.Itoa(run.Employees))
	cmd.Dir = reg.harnessDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	narrator := &phaseNarrator{record: func(step string) { reg.recordStep(run, step) }}
	cmd.Stdout = narrator
	cmd.Stderr = narrator

	reg.mu.Lock()
	run.cmd = cmd
	reg.mu.Unlock()

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("seeding a company of %d: %v: %s", run.Employees, err, narrator.tail())
	}
	return nil
}

// seededCompany is the size of the company currently in the database, or zero
// when there is not a finished one.
func (reg *Registry) seededCompany() (int, error) {
	cmd := exec.Command(filepath.Join("bin", "seed-company.sh"), "--check")
	cmd.Dir = reg.harnessDir

	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}

	// No marker means no company: a seed that died halfway writes nothing, and
	// that is deliberately indistinguishable from never having seeded.
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0, nil
	}

	var marker struct {
		Employees int `json:"employees"`
	}
	if err := json.Unmarshal([]byte(trimmed), &marker); err != nil {
		return 0, fmt.Errorf("the seed marker is not JSON: %w", err)
	}
	return marker.Employees, nil
}

// launch starts run.sh and hands the run to wait().
func (reg *Registry) launch(run *Run, scenarioPath string, env map[string]string) error {
	logFile, err := os.Create(run.LogPath)
	if err != nil {
		return err
	}

	cmd := exec.Command("bin/run.sh", scenarioPath)
	cmd.Dir = reg.harnessDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	// A fresh process group. run.sh spawns k6 AND an ssh sampler that outlives a
	// naive kill of the parent -- that exact leak happened before, leaving remote
	// samplers running for an hour. Killing the group takes the whole tree down.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Env = append(os.Environ(), "RUN_STAMP="+run.ID)

	// Named for the results directory rather than left to the machine to work
	// out. run.sh falls back to the short hostname, which is enough to tell one
	// box from another but not to match what the dashboard calls it — and the
	// two Fedora boxes on this tailnet both report `fedora`.
	if reg.machine != "" {
		cmd.Env = append(cmd.Env, "GENERATOR_MACHINE="+reg.machine)
	}

	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return err
	}

	reg.mu.Lock()
	run.cmd = cmd
	run.State = StateRunning
	run.Step = ""
	// Restarted here rather than at registration: the clock a reader cares
	// about is the load test's, and a company that took a minute to build is
	// not part of it.
	run.StartedAt = time.Now()
	reg.mu.Unlock()

	go reg.wait(run, logFile)
	return nil
}

// failBeforeStarting records a run that never reached k6.
func (reg *Registry) failBeforeStarting(run *Run, err error) {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	if run.State == StateCanceled {
		return
	}

	finished := time.Now()
	run.State = StateFailed
	run.Error = err.Error()
	run.Step = ""
	run.FinishedAt = &finished
}

func (reg *Registry) recordStep(run *Run, step string) {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	if run.State == StateSeeding {
		run.Step = step
	}
}

func (reg *Registry) cancelled(run *Run) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return run.State == StateCanceled
}

// companySize is how many employees a run needs to exist.
//
// Under the seeded-company model the number asked for IS the company: every
// employee is online, so the run needs exactly that many identities. Scenarios
// name it differently — VUS for the spread scenarios, PEOPLE for the hot room —
// and a scenario that names neither (smoke) needs no company of its own.
func companySize(env map[string]string) int {
	largest := 0
	for _, lever := range []string{"VUS", "PEOPLE", "USER_POOL"} {
		if raw, ok := env[lever]; ok {
			if n, err := strconv.Atoi(raw); err == nil && n > largest {
				largest = n
			}
		}
	}
	return largest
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
	if !run.Active() {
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
		if r.Active() {
			return r
		}
	}
	return nil
}

// ShutdownAll terminates anything still running, so stopping the service does
// not leave a load test hammering the target with nothing supervising it.
func (reg *Registry) ShutdownAll() {
	for _, run := range reg.List() {
		if run.Active() {
			_ = reg.Cancel(run.ID)
		}
	}
}
