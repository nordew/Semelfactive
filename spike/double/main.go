// Command double is the phase 1 spike target: it records tool calls and holds
// one of them at a barrier. It is throwaway and is not sfdouble.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type request struct {
	Run          string            `json:"run"`
	ReceivedAt   time.Time         `json:"received_at"`
	Headers      map[string]string `json:"headers"`
	Body         json.RawMessage   `json:"body"`
	Held         bool              `json:"held"`
	Committed    bool              `json:"committed"`
	ClientGoneAt *time.Time        `json:"client_gone_at"`
	ReleasedAt   *time.Time        `json:"released_at"`
}

type snapshot struct {
	Requests []request `json:"requests"`
	Commits  int       `json:"commits"`
}

type plan struct {
	mode    string
	taken   bool
	reached chan struct{}
	release chan struct{}
}

type double struct {
	mu       sync.Mutex
	requests []*request
	plans    map[string]*plan
	stop     chan struct{}
}

func newDouble() *double {
	return &double{plans: map[string]*plan{}, stop: make(chan struct{})}
}

// close frees held handlers so that shutdown does not wait for a release
func (d *double) close() { close(d.stop) }

func (d *double) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tool", d.tool)
	mux.HandleFunc("POST /control/arm", d.arm)
	mux.HandleFunc("GET /control/barrier", d.barrier)
	mux.HandleFunc("POST /control/release", d.release)
	mux.HandleFunc("GET /control/records", d.records)
	return mux
}

func (d *double) tool(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || !json.Valid(body) {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	req := &request{Run: r.Header.Get("X-Run"), ReceivedAt: time.Now().UTC(), Headers: map[string]string{}, Body: body}
	for name := range r.Header {
		if strings.HasPrefix(name, "Sf-") {
			req.Headers[name] = r.Header.Get(name)
		}
	}

	d.mu.Lock()
	d.requests = append(d.requests, req)
	p := d.plans[req.Run]
	hold := p != nil && !p.taken
	if hold {
		p.taken = true
		req.Held = true
	}
	req.Committed = !hold || p.mode == "kill_post"
	d.mu.Unlock()

	if hold {
		close(p.reached)
		d.hold(r.Context(), p, req)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"status":"ok"}`) // a killed caller cannot be told about a write error
}

// hold blocks until release, noting when the caller's connection drops first
func (d *double) hold(ctx context.Context, p *plan, req *request) {
	gone := ctx.Done()
	for {
		select {
		case <-gone:
			now := time.Now().UTC()
			d.mu.Lock()
			req.ClientGoneAt = &now
			d.mu.Unlock()
			gone = nil
		case <-p.release:
			return
		case <-d.stop:
			return
		}
	}
}

func (d *double) arm(w http.ResponseWriter, r *http.Request) {
	var in struct{ Run, Mode string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || (in.Mode != "kill_pre" && in.Mode != "kill_post") {
		http.Error(w, "mode must be kill_pre or kill_post", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.plans[in.Run] = &plan{mode: in.Mode, reached: make(chan struct{}), release: make(chan struct{})}
	w.WriteHeader(http.StatusNoContent)
}

func (d *double) plan(run string) *plan {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.plans[run]
}

func (d *double) barrier(w http.ResponseWriter, r *http.Request) {
	p := d.plan(r.URL.Query().Get("run"))
	ms, err := strconv.Atoi(r.URL.Query().Get("wait_ms"))
	if p == nil || err != nil {
		http.Error(w, "need an armed run and wait_ms", http.StatusBadRequest)
		return
	}
	select {
	case <-p.reached:
		d.records(w, r)
	case <-time.After(time.Duration(ms) * time.Millisecond):
		http.Error(w, "barrier not reached", http.StatusRequestTimeout)
	case <-r.Context().Done():
	case <-d.stop:
	}
}

func (d *double) release(w http.ResponseWriter, r *http.Request) {
	run := r.URL.Query().Get("run")
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.plans[run]
	if p == nil {
		http.Error(w, "run is not armed", http.StatusBadRequest)
		return
	}
	now := time.Now().UTC()
	for _, req := range d.requests {
		if req.Run == run && req.Held && req.ReleasedAt == nil {
			req.ReleasedAt = &now
			close(p.release)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *double) records(w http.ResponseWriter, r *http.Request) {
	run := r.URL.Query().Get("run")
	s := snapshot{Requests: []request{}}
	d.mu.Lock()
	for _, req := range d.requests {
		if req.Run != run {
			continue
		}
		s.Requests = append(s.Requests, *req)
		if req.Committed {
			s.Commits++
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s) // the harness fails on a short body
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := newDouble()
	srv := &http.Server{Addr: ":8080", Handler: d.routes(), ReadHeaderTimeout: 5 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	d.close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		_, _ = os.Stderr.WriteString("double: " + err.Error() + "\n")
		os.Exit(1)
	}
}
