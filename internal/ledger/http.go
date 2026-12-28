package ledger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxWriteBody   = 1 << 20
	maxControlBody = 4 << 10
	// MaxBarrierWait bounds one long poll, so a server can set its write timeout above it.
	MaxBarrierWait = time.Minute
)

// service maps one double to its operation and the business field that names an effect
type service struct {
	name, op, keyField string
}

func lookupService(r *http.Request) (service, bool) {
	for _, s := range []service{
		{name: "billing", op: "charge", keyField: "order_id"},
		{name: "mail", op: "send", keyField: "message_ref"},
		{name: "deploy", op: "release", keyField: "release_tag"},
	} {
		if s.name == r.PathValue("service") && s.op == r.PathValue("op") {
			return s, true
		}
	}
	return service{}, false
}

// validText reports whether Postgres can store s in a text column
func validText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// ServiceHandler serves the writes and reads the runtimes use.
func (d *Double) ServiceHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/{service}/{op}", d.write)
	mux.HandleFunc("GET /v1/{service}/{op}", d.read)
	return mux
}

// ControlHandler serves the harness. Keep it off the port that faults are applied to.
// It refuses cross-origin writes, so a web page cannot arm or release a run.
func (d *Double) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /control/arm", d.handleArm)
	mux.HandleFunc("GET /control/barrier", d.handleBarrier)
	mux.HandleFunc("POST /control/release", d.handleRelease)
	mux.HandleFunc("GET /control/pending", d.handlePending)
	return http.NewCrossOriginProtection().Handler(mux)
}

func (d *Double) write(w http.ResponseWriter, r *http.Request) {
	svc, ok := lookupService(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown service or operation")
		return
	}
	runID := r.Header.Get("X-Run-Id")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "missing X-Run-Id header")
		return
	}
	if !validText(runID) {
		writeError(w, http.StatusBadRequest, "X-Run-Id must be UTF-8 without NUL")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWriteBody))
	if err != nil {
		writeBodyError(w, err)
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		writeError(w, http.StatusBadRequest, "body must be a JSON object")
		return
	}
	key, ok := fields[svc.keyField].(string)
	if !ok || key == "" || !validText(key) {
		writeError(w, http.StatusBadRequest, "body needs a non-empty string without NUL in "+svc.keyField)
		return
	}
	if d.stopped() {
		writeError(w, http.StatusServiceUnavailable, errInterrupted.Error())
		return
	}

	hash := sha256.Sum256(body)
	effect := Effect{
		Service:     svc.name,
		Op:          svc.op,
		BusinessKey: key,
		PayloadHash: hash[:],
		RequestID:   newRequestID(),
		TraceID:     traceID(r.Header.Get("Traceparent")),
	}
	after, err := d.apply(context.WithoutCancel(r.Context()), runID, effect)
	if err != nil {
		d.cfg.Logger.Error("write", "run_id", runID, "request_id", effect.RequestID, "err", err)
	}
	switch {
	case after == cutConnection:
		d.cut(w)
	case after == answer500 || err != nil:
		writeError(w, http.StatusInternalServerError, "internal error")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"request_id": effect.RequestID, "business_key": key})
	}
}

// cut resets the TCP connection so that the caller gets no status at all
func (d *Double) cut(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		// only a non HTTP/1 transport gets here, which the double is never served on
		d.cfg.Logger.Error("cut connection", "err", err)
		writeError(w, http.StatusBadGateway, "connection could not be cut")
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		// linger 0 turns the close into a reset. It fails only when the caller is already gone.
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close() // nothing is left to tell the caller
}

func (d *Double) read(w http.ResponseWriter, r *http.Request) {
	svc, ok := lookupService(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown service or operation")
		return
	}
	path := d.cfg.Reads[svc.name]
	if path.Mode == ReadNone {
		writeError(w, http.StatusNotImplemented, "no read path")
		return
	}
	key := r.URL.Query().Get(svc.keyField)
	if key == "" {
		writeError(w, http.StatusBadRequest, "need query parameter "+svc.keyField)
		return
	}
	if !validText(key) {
		writeError(w, http.StatusBadRequest, svc.keyField+" must be UTF-8 without NUL")
		return
	}
	var lag time.Duration
	if path.Mode == ReadEventual {
		lag = path.Lag
	}
	var n int
	err := d.db(r.Context(), func(ctx context.Context) (err error) {
		n, err = d.ledger.Count(ctx, svc.name, svc.op, key, lag)
		return err
	})
	if err != nil {
		d.internalError(w, "read", err)
		return
	}
	status := http.StatusOK
	if n == 0 {
		status = http.StatusNotFound
	}
	writeJSON(w, status, map[string]any{"found": n > 0, "count": n})
}

// Armed is the reply to POST /control/arm.
type Armed struct {
	RunID   string `json:"run_id"`
	Fault   Fault  `json:"fault"`
	DelayMS int64  `json:"delay_ms,omitempty"`
}

func (d *Double) handleArm(w http.ResponseWriter, r *http.Request) {
	var in ArmRequest
	if !readControl(w, r, &in) {
		return
	}
	delay, err := d.arm(in)
	if err != nil {
		writeControlError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, Armed{RunID: in.RunID, Fault: in.Fault, DelayMS: delay.Milliseconds()})
}

func (d *Double) handleBarrier(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	runID := query.Get("run_id")
	if runID == "" || !validText(runID) {
		writeError(w, http.StatusBadRequest, "run_id must be non-empty UTF-8 without NUL")
		return
	}
	var wait time.Duration
	if v := query.Get("wait_ms"); v != "" {
		ms, err := strconv.ParseInt(v, 10, 64)
		if err != nil || ms < 0 || ms > MaxBarrierWait.Milliseconds() {
			writeError(w, http.StatusBadRequest, "wait_ms must be 0 to 60000")
			return
		}
		wait = time.Duration(ms) * time.Millisecond
	}
	p := d.plan(runID)
	if p == nil {
		writeControlError(w, errNotArmed)
		return
	}
	// checked first so that a zero wait does not race the timer
	select {
	case <-p.reached:
		writeJSON(w, http.StatusOK, p.info)
		return
	default:
	}
	select {
	case <-p.reached:
		writeJSON(w, http.StatusOK, p.info)
	case <-time.After(wait):
		writeError(w, http.StatusRequestTimeout, "barrier not reached")
	case <-r.Context().Done():
	case <-d.life.Done():
		writeError(w, http.StatusServiceUnavailable, errInterrupted.Error())
	}
}

func (d *Double) handleRelease(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RunID string `json:"run_id"`
	}
	if !readControl(w, r, &in) {
		return
	}
	if in.RunID == "" || !validText(in.RunID) {
		writeError(w, http.StatusBadRequest, "run_id must be non-empty UTF-8 without NUL")
		return
	}
	if err := d.releaseRun(in.RunID); err != nil {
		writeControlError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Double) handlePending(w http.ResponseWriter, r *http.Request) {
	runID := r.URL.Query().Get("run_id")
	if !validText(runID) {
		writeError(w, http.StatusBadRequest, "run_id must be UTF-8 without NUL")
		return
	}
	var pending []Pending
	err := d.db(r.Context(), func(ctx context.Context) (err error) {
		pending, err = d.ledger.Pending(ctx, runID)
		return err
	})
	if err != nil {
		d.internalError(w, "pending", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": pending, "errors": d.errorsFor(runID)})
}

func (d *Double) internalError(w http.ResponseWriter, what string, err error) {
	d.cfg.Logger.Error(what, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// readControl decodes exactly one JSON object with known fields, or replies and returns false
func readControl(w http.ResponseWriter, r *http.Request, into any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxControlBody))
	if err != nil {
		writeBodyError(w, err)
		return false
	}
	// the decoder would silently replace bad bytes and so change the run id
	if !utf8.Valid(body) {
		writeError(w, http.StatusBadRequest, "body must be UTF-8")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		writeBodyError(w, err)
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "body must be one JSON object")
		return false
	}
	return true
}

// traceID returns the trace id of a W3C traceparent header, or "" if there is none
func traceID(header string) string {
	parts := strings.Split(header, "-")
	if len(parts) < 4 || len(parts[1]) != 32 || parts[1] == strings.Repeat("0", 32) {
		return ""
	}
	if _, err := hex.DecodeString(parts[1]); err != nil {
		return ""
	}
	return parts[1]
}

func writeControlError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, errNotArmed):
		status = http.StatusNotFound
	case errors.Is(err, errArmed), errors.Is(err, errNotHeld):
		status = http.StatusConflict
	case errors.Is(err, errInterrupted):
		status = http.StatusServiceUnavailable
	case errors.Is(err, errTooMany):
		status = http.StatusTooManyRequests
	}
	writeError(w, status, err.Error())
}

func writeBodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	writeError(w, http.StatusBadRequest, "bad body")
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // a caller that has gone cannot be told
}
