package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Bytes of log returned by default. Enough to see what k6 is doing without
// shipping a multi-megabyte file to a browser on every poll.
const defaultLogTail = 16 * 1024

type API struct {
	registry *Registry
	token    string
	mux      *http.ServeMux
}

func NewAPI(registry *Registry, token string) http.Handler {
	api := &API{registry: registry, token: token, mux: http.NewServeMux()}

	api.mux.HandleFunc("GET /healthz", api.health)
	api.mux.HandleFunc("GET /runs", api.list)
	api.mux.HandleFunc("POST /runs", api.start)
	api.mux.HandleFunc("GET /runs/{id}", api.show)
	api.mux.HandleFunc("GET /runs/{id}/log", api.log)
	api.mux.HandleFunc("GET /runs/{id}/progress", api.progress)
	api.mux.HandleFunc("POST /runs/{id}/cancel", api.cancel)
	api.mux.HandleFunc("POST /runs/{id}/publish", api.publish)
	api.mux.HandleFunc("GET /scenarios", api.scenarios)
	api.mux.HandleFunc("GET /variants", api.variants)
	api.mux.HandleFunc("POST /variants/{name}/switch", api.switchVariant)

	return api
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Unauthenticated liveness, so a client can tell "runner is down" from
	// "runner rejected me" without holding a token.
	if r.URL.Path == "/healthz" {
		a.mux.ServeHTTP(w, r)
		return
	}

	// A browser cannot set a custom header on a cross-origin request without a
	// preflight, and no CORS headers are ever sent here — so requiring this
	// header also blocks a malicious page from driving the service through the
	// user's browser, not just an unauthenticated caller.
	given := r.Header.Get("X-Runner-Token")
	if subtle.ConstantTimeCompare([]byte(given), []byte(a.token)) != 1 {
		writeError(w, http.StatusUnauthorized, "missing or invalid X-Runner-Token")
		return
	}

	a.mux.ServeHTTP(w, r)
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	active := a.registry.Active()
	body := map[string]any{"ok": true, "busy": active != nil}
	if active != nil {
		body["active_run"] = active.ID
	}

	// Which machine answered.
	//
	// The dashboard reaches runners by IP — a container cannot resolve MagicDNS,
	// so the address is resolved on the host and passed in — and an address that
	// has moved would otherwise be undetectable: the wrong box answers happily
	// and every run it produces is labelled with the machine the dashboard meant
	// to ask. Naming itself here is what lets the caller notice instead.
	if machine := a.registry.Machine(); machine != "" {
		body["machine"] = machine
	}

	writeJSON(w, http.StatusOK, body)
}

func (a *API) scenarios(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"scenarios": allowedScenarios})
}

func (a *API) list(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"runs": a.registry.List()})
}

func (a *API) start(w http.ResponseWriter, r *http.Request) {
	var req StartRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	run, err := a.registry.Start(req)
	if err != nil {
		// Busy and mid-switch are normal conditions a UI should render, not
		// server faults: the request was fine, the moment was not.
		if errors.Is(err, ErrBusy) || errors.Is(err, ErrSwitching) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, run)
}

// runView is a run plus what it recorded about the server it is measuring.
//
// Embedded so the run's own fields stay where callers already expect them. The
// server record is read from the run's results directory on demand rather than
// held here, because bin/run.sh is what writes it — and reading it back means
// the live page and the imported one describe the server from the same source
// rather than from two.
type runView struct {
	*Run
	Server map[string]string `json:"server,omitempty"`
}

func (a *API) show(w http.ResponseWriter, r *http.Request) {
	run, ok := a.registry.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such run")
		return
	}

	writeJSON(w, http.StatusOK, runView{
		Run:    run,
		Server: serverFromConfig(filepath.Join(a.registry.harnessDir, run.ResultsDir)),
	})
}

func (a *API) cancel(w http.ResponseWriter, r *http.Request) {
	if err := a.registry.Cancel(r.PathValue("id")); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	run, _ := a.registry.Get(r.PathValue("id"))
	writeJSON(w, http.StatusOK, run)
}

// progress is the live "is it coping" view: bucketed p95 latency and server CPU
// while a run is in flight.
func (a *API) progress(w http.ResponseWriter, r *http.Request) {
	run, ok := a.registry.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such run")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, a.registry.Progress(run))
}

// variants reports what may be deployed, what is deployed, and whether a switch
// is under way.
//
// The deployed variant is read from the machine under test on every call rather
// than remembered here: this service does not own that state, and reporting the
// last variant it was asked for would be confidently wrong exactly when someone
// has deployed by hand.
func (a *API) variants(w http.ResponseWriter, r *http.Request) {
	available, err := readVariants(a.registry.harnessDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	body := map[string]any{
		"variants": available,
		"state":    a.registry.VariantStatus(),
	}

	// A box that cannot be reached is reported as such rather than failing the
	// request: the list of variants is still useful, and the caller needs to be
	// able to say "I could not tell" instead of guessing.
	if current, err := currentVariant(a.registry.harnessDir); err != nil {
		body["current_error"] = err.Error()
	} else {
		body["current"] = current
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// switchVariant deploys one of the manifest's variants to the machine under
// test.
//
// The name is checked against variants.json before anything is executed, so a
// caller chooses from a fixed set exactly as it does with scenarios, and can
// never name an image, a ref, a host or a command.
func (a *API) switchVariant(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	known, err := knownVariant(a.registry.harnessDir, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !known {
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("unknown variant %q", name))
		return
	}

	if err := a.registry.SwitchVariant(name); err != nil {
		// Busy is a normal condition a UI should render, not a server fault: a
		// switch restarts the application under test, so it must not happen
		// while a run is measuring it.
		if errors.Is(err, ErrBusy) {
			writeError(w, http.StatusConflict, "a load test is running — switching now would restart the server under it")
			return
		}
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"state": a.registry.VariantStatus()})
}

// publish re-ships a finished run's results. Runs publish themselves on
// completion; this exists so a failed publish can be retried without re-running
// the load test.
func (a *API) publish(w http.ResponseWriter, r *http.Request) {
	run, ok := a.registry.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such run")
		return
	}
	if run.Active() {
		writeError(w, http.StatusConflict, "run is still in progress")
		return
	}

	go a.registry.Publish(run.ID)
	writeJSON(w, http.StatusAccepted, map[string]string{"publish_state": "publishing"})
}

// log returns the tail of a run's output as plain text.
func (a *API) log(w http.ResponseWriter, r *http.Request) {
	run, ok := a.registry.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such run")
		return
	}

	file, err := os.Open(run.LogPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "log unavailable")
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if info.Size() > defaultLogTail {
		if _, err := file.Seek(info.Size()-defaultLogTail, io.SeekStart); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	body, err := io.ReadAll(file)
	if err != nil {
		return
	}

	// A mid-line seek leaves a partial first line; drop it rather than show a
	// fragment that reads like corrupted output.
	if info.Size() > defaultLogTail {
		if idx := strings.IndexByte(string(body), '\n'); idx >= 0 {
			body = body[idx+1:]
		}
	}
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
