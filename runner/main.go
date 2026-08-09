// runner — a small local service that launches campfire-stress load tests.
//
// It exists so the Readout dashboard can start a run from a browser while the
// work happens on this machine, which is where k6 lives and where results are
// written.
//
// Deliberately NOT a general command executor. The command is fixed (bin/run.sh),
// the scenario must be one of a known set, and every lever is parsed and
// re-serialised before it reaches the process (see params.go). It binds loopback
// only and requires a shared token, because an HTTP endpoint on a developer
// machine that spawns processes is exactly the thing a malicious web page would
// like to reach.
//
//	go build -o bin/runner ./runner
//	bin/runner --harness . --addr 127.0.0.1:7881
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	var (
		addr       = flag.String("addr", "127.0.0.1:7881", "listen address; host may be 'tailscale' to bind this machine's tailnet IPv4")
		harness    = flag.String("harness", ".", "path to the campfire-stress checkout")
		tokenFile  = flag.String("token-file", "", "file holding the shared token (default <harness>/.runner-token)")
		publishCmd = flag.String("publish-cmd", "", "command run after each finished run, to ship results to the dashboard")
		machine    = flag.String("machine", "", "which generator machine this is, as the dashboard names it (e.g. mac, desktop)")
		rebuild    = flag.Bool("rebuild-progress", false, "rebuild progress.json for the named results directories (default: every run under <harness>/results), then exit")
	)
	flag.Parse()

	listenAddr, err := resolveAddr(*addr)
	if err != nil {
		log.Fatalf("resolving --addr: %v", err)
	}

	harnessDir, err := filepath.Abs(*harness)
	if err != nil {
		log.Fatalf("resolving harness dir: %v", err)
	}

	// Fail at startup rather than on the first run: a runner pointed at the
	// wrong directory would otherwise look healthy and then fail every launch.
	if _, err := os.Stat(filepath.Join(harnessDir, "bin", "run.sh")); err != nil {
		log.Fatalf("no bin/run.sh under %s — is --harness pointing at the campfire-stress checkout?", harnessDir)
	}

	// A maintenance pass over results already on disk, not a service: it needs
	// no token and no listener, and every run it touches has long since
	// finished. Runs from before progress.json existed have no charts on the
	// dashboard's historical page until this has been run once.
	if *rebuild {
		if err := rebuildProgress(harnessDir, flag.Args()); err != nil {
			log.Fatalf("rebuilding progress: %v", err)
		}
		return
	}

	path := *tokenFile
	if path == "" {
		path = filepath.Join(harnessDir, ".runner-token")
	}
	token, err := loadOrCreateToken(path)
	if err != nil {
		log.Fatalf("token: %v", err)
	}

	registry := NewRegistry(RegistryOptions{
		HarnessDir: harnessDir,
		PublishCmd: *publishCmd,
		Machine:    *machine,
	})
	server := &http.Server{
		Addr:    listenAddr,
		Handler: NewAPI(registry, token),

		// A run can last many minutes, but no single request should: the API is
		// poll-based precisely so a launch returns immediately.
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("runner listening on %s (harness: %s, machine: %s)",
			listenAddr, harnessDir, describeMachine(*machine))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	log.Println("shutting down; terminating any active run")

	// Order matters: stop accepting first, then kill the child tree. Leaving a
	// load test running with nothing supervising it would keep hammering the
	// target with no way to stop it short of finding the pid by hand.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	registry.ShutdownAll()
}

// describeMachine says so plainly when this runner has no name, rather than
// logging an empty field that reads as a formatting bug.
func describeMachine(machine string) string {
	if machine == "" {
		return "unnamed (bin/run.sh will record the hostname)"
	}
	return machine
}

// loadOrCreateToken reads the shared token, generating one on first run.
func loadOrCreateToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		token := trimSpace(string(data))
		if token == "" {
			return "", fmt.Errorf("%s is empty", path)
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	token, err := randomToken()
	if err != nil {
		return "", err
	}
	// 0600: the token is the only thing standing between a local process and the
	// ability to start load tests.
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	log.Printf("generated a new token at %s", path)
	return token, nil
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}
