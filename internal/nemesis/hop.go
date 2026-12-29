package nemesis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxHopBody = 1 << 20
	// above the longest the double holds a request
	hopTimeout = 11 * time.Minute
	runHeader  = "X-Run-Id"
)

// Hop is the reverse proxy in front of the gateway position that makes F7: when
// switched on for a run it delivers one write of that run a second time.
type Hop struct {
	upstream  *url.URL
	transport *http.Transport
	// life ends at Close and takes the deliveries in flight with it
	life context.Context
	end  context.CancelFunc

	mu   sync.Mutex
	runs map[string]*HopStatus
}

// HopStatus is what the hop holds of one run.
type HopStatus struct {
	// Outstanding counts requests that are not done with, copies included.
	Outstanding int `json:"outstanding"`
	// Copies counts second deliveries that the upstream answered.
	Copies int `json:"copies"`
	// Armed means the next write of the run will be copied.
	Armed bool `json:"armed"`
}

// NewHop returns a Hop in front of upstream. Call Close before shutting its
// server down.
func NewHop(upstream *url.URL) *Hop {
	life, end := context.WithCancel(context.Background())
	return &Hop{
		upstream: upstream,
		// no keep-alives: a transport may resend by itself on a reused connection, and
		// no compression, which would add a header the caller did not send
		transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		life:      life,
		end:       end,
		runs:      map[string]*HopStatus{},
	}
}

// Close ends the deliveries in flight.
func (h *Hop) Close() { h.end() }

// Handler is the data path.
func (h *Hop) Handler() http.Handler { return http.HandlerFunc(h.forward) }

// errTooLarge reports a response that cannot be handed on whole
var errTooLarge = errors.New("response over the hop's cap")

// state returns the status of a run. The caller holds h.mu.
func (h *Hop) state(run string) *HopStatus {
	s := h.runs[run]
	if s == nil {
		s = &HopStatus{}
		h.runs[run] = s
	}
	return s
}

func (h *Hop) update(run string, change func(*HopStatus)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(h.state(run))
}

// status reads without creating an entry
func (h *Hop) status(run string) HopStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.runs[run]; s != nil {
		return *s
	}
	return HopStatus{}
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func (h *Hop) forward(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHopBody))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	run := r.Header.Get(runHeader)
	// no runtime here traces, and the double records the trace id it is sent
	if r.Method == http.MethodPost && run != "" && r.Header.Get("Traceparent") == "" {
		r.Header.Set("Traceparent", traceparent(run))
	}
	h.update(run, func(s *HopStatus) { s.Outstanding++ })
	defer h.update(run, func(s *HopStatus) { s.Outstanding-- })

	// a caller that gives up does not undo a late commit
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), hopTimeout)
	defer cancel()
	defer context.AfterFunc(h.life, cancel)()

	first, err := h.deliver(ctx, r, body)
	switch {
	case errors.Is(err, errTooLarge):
		http.Error(w, err.Error(), http.StatusBadGateway)
	case err != nil:
		cut(w)
	default:
		reply(w, first)
	}
	if r.Method != http.MethodPost || !h.take(run) {
		return
	}
	if _, err := h.deliver(ctx, r, body); err == nil {
		h.update(run, func(s *HopStatus) { s.Copies++ })
	}
}

// take consumes the switch of a run
func (h *Hop) take(run string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.state(run)
	armed := s.Armed
	s.Armed = false
	return armed
}

// deliver sends the request as it was received
func (h *Hop) deliver(ctx context.Context, r *http.Request, body []byte) (answer, error) {
	target := *h.upstream
	target.Path, target.RawPath, target.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Host = r.Host
	req.Header = forwardable(r.Header)
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "") // stops the transport adding its own
	}
	res, err := h.transport.RoundTrip(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = res.Body.Close() }() // read in full below
	// one byte over, to tell a full body from a cut one
	got, err := io.ReadAll(io.LimitReader(res.Body, maxHopBody+1))
	if err != nil {
		return answer{}, err
	}
	if len(got) > maxHopBody {
		return answer{}, errTooLarge
	}
	return answer{status: res.StatusCode, header: forwardable(res.Header), body: got}, nil
}

// forwardable drops the headers that belong to one connection
func forwardable(in http.Header) http.Header {
	out := in.Clone()
	for _, line := range in.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			out.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate",
		"Transfer-Encoding", "Te", "Trailer", "Upgrade",
	} {
		out.Del(name)
	}
	return out
}

// reply answers in full, so that the caller is served before any copy is sent
func reply(w http.ResponseWriter, a answer) {
	for name, values := range a.header {
		w.Header()[name] = values
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(a.body)))
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body) // a caller that has gone cannot be told
	_ = http.NewResponseController(w).Flush()
}

// cut resets the caller's connection, which is what the lost upstream looked like
func cut(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		// only a non HTTP/1 transport gets here, which the hop is never served on
		http.Error(w, "connection could not be cut", http.StatusBadGateway)
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		// linger 0 turns the close into a reset. It fails only when the caller is already gone.
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close() // nothing is left to tell the caller
}

type hopRun struct {
	RunID string `json:"run_id"`
}

// Control serves the harness.
func (h *Hop) Control() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hop/duplicate", func(w http.ResponseWriter, r *http.Request) {
		var in hopRun
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHopBody)).Decode(&in); err != nil || in.RunID == "" {
			http.Error(w, "need run_id", http.StatusBadRequest)
			return
		}
		h.update(in.RunID, func(s *HopStatus) { s.Armed = true })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /hop/status", func(w http.ResponseWriter, r *http.Request) {
		out := h.status(r.URL.Query().Get("run_id"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out) // a caller that has gone cannot be told
	})
	mux.HandleFunc("POST /hop/reset", func(w http.ResponseWriter, _ *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		for run, s := range h.runs {
			s.Armed, s.Copies = false, 0
			if s.Outstanding == 0 {
				delete(h.runs, run)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return http.NewCrossOriginProtection().Handler(mux)
}

// ServeHop serves a Hop until ctx ends or a server fails. It closes both
// listeners.
func ServeHop(ctx context.Context, upstream *url.URL, data, ctl net.Listener) error {
	hop := NewHop(upstream)
	defer hop.Close()
	servers := []*http.Server{
		// no write timeout on the data port: a held response is the point
		{Handler: hop.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute},
		{Handler: hop.Control(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second},
	}
	failed := make(chan error, len(servers))
	for i, l := range []net.Listener{data, ctl} {
		go func() { failed <- servers[i].Serve(l) }()
	}
	var errs []error
	running := len(servers)
	select {
	case <-ctx.Done():
	case err := <-failed:
		errs = append(errs, err)
		running--
	}
	hop.Close()
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, s := range servers {
		errs = append(errs, s.Shutdown(shutdown))
	}
	for range running {
		if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type hopClient struct {
	client *http.Client
	base   string
}

func (c hopClient) duplicate(ctx context.Context, run string) error {
	return call(ctx, c.client, http.MethodPost, c.base+"/hop/duplicate", hopRun{run}, nil)
}

func (c hopClient) status(ctx context.Context, run string) (HopStatus, error) {
	var s HopStatus
	err := call(ctx, c.client, http.MethodGet, c.base+"/hop/status?run_id="+url.QueryEscape(run), nil, &s)
	return s, err
}

func (c hopClient) reset(ctx context.Context) error {
	return call(ctx, c.client, http.MethodPost, c.base+"/hop/reset", nil, nil)
}
