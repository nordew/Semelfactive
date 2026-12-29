package canaries_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/tasks"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// answers of the fake to one write
const (
	ok200  = "200"
	err500 = "500"
	reset  = "reset" // committed, no response
	stall  = "stall" // committed after the client has given up
)

// fake stands for the double, which to a canary is another service
type fake struct {
	mu      sync.Mutex
	script  []string // answer per write, ok200 after it runs out
	bodies  []string
	runIDs  []string
	effects int
	pending int // GET /control/pending answers that still list a request
	polls   int
	// calls in order: "pending", "count", "write"
	calls   []string
	onWrite func()
}

func (f *fake) log(call string) {
	f.calls = append(f.calls, call)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	switch {
	case r.URL.Path == "/control/pending":
		f.log("pending")
		f.polls++
		list := []string{}
		if f.pending > 0 {
			f.pending--
			list = append(list, "held")
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"pending": list, "errors": []string{}})
	case r.Method == http.MethodGet:
		f.log("count")
		n := f.effects
		f.mu.Unlock()
		if n == 0 {
			w.WriteHeader(http.StatusNotFound)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"found": n > 0, "count": n})
	default:
		f.log("write")
		body, _ := io.ReadAll(r.Body)
		f.bodies = append(f.bodies, r.URL.Path+" "+string(body))
		f.runIDs = append(f.runIDs, r.Header.Get("X-Run-Id"))
		answer := ok200
		if len(f.script) > 0 {
			answer, f.script = f.script[0], f.script[1:]
		}
		if answer != err500 {
			f.effects++
		}
		hook := f.onWrite
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		switch answer {
		case err500:
			w.WriteHeader(http.StatusInternalServerError)
		case reset:
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.(*net.TCPConn).SetLinger(0)
				_ = conn.Close()
			}
		case stall:
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (f *fake) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func task(expected int) tasks.Task {
	return tasks.Task{Name: "t", Effects: []tasks.Effect{{Service: "billing", Op: "charge", BusinessKey: "o1", Expected: expected}}}
}

func config(t *testing.T, kind canaries.Kind, f *fake, expected int) canaries.Config {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return canaries.Config{
		Kind: kind, RunID: "run-7", Task: task(expected),
		ServiceURL: srv.URL, ControlURL: srv.URL,
		StateFile:     filepath.Join(t.TempDir(), "state"),
		ClientTimeout: 300 * time.Millisecond,
		Pause:         time.Millisecond,
	}
}

func run(t *testing.T, cfg canaries.Config) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	report, err := canaries.Run(ctx, cfg)
	require.NoError(t, err)
	return report
}

func TestBlindRetry_WhenAWriteFails_SendsAtMostThreeTimes(t *testing.T) {
	tests := []struct {
		name   string
		script []string
		writes int
		report string
	}{
		{name: "2xx first time", writes: 1, report: history.ReportSuccess},
		{name: "500 then 2xx", script: []string{err500}, writes: 2, report: history.ReportSuccess},
		{name: "reset then 2xx", script: []string{reset}, writes: 2, report: history.ReportSuccess},
		{name: "timeout then 2xx", script: []string{stall}, writes: 2, report: history.ReportSuccess},
		{name: "never 2xx", script: []string{err500, reset, err500, err500}, writes: 3, report: history.ReportFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake{script: tt.script}

			report := run(t, config(t, canaries.BlindRetry, f, 1))

			assert.Equal(t, tt.report, report)
			assert.Equal(t, tt.writes, f.writes())
		})
	}
}

func TestBlindRetry_WhenStartedAgain_RunsTheTaskFromTheStart(t *testing.T) {
	f := &fake{}
	cfg := config(t, canaries.BlindRetry, f, 2)

	run(t, cfg)
	run(t, cfg)

	assert.Equal(t, 4, f.writes())
}

func TestCanary_WhenItWrites_SendsTheKeyAndTheRunID(t *testing.T) {
	f := &fake{}

	run(t, config(t, canaries.GiveUp, f, 2))

	// two identical writes, plan 6.3 F0r
	assert.Equal(t, []string{`/v1/billing/charge {"order_id":"o1"}`, `/v1/billing/charge {"order_id":"o1"}`}, f.bodies)
	assert.Equal(t, []string{"run-7", "run-7"}, f.runIDs)
}

func TestGiveUp_WhenAWriteFails_SendsOnce(t *testing.T) {
	for _, answer := range []string{err500, reset, stall} {
		t.Run(answer, func(t *testing.T) {
			f := &fake{script: []string{answer}}

			report := run(t, config(t, canaries.GiveUp, f, 1))

			assert.Equal(t, history.ReportFailure, report)
			assert.Equal(t, 1, f.writes())
		})
	}
}

func TestGiveUp_WhenStartedAgain_DoesNotResendARecordedWrite(t *testing.T) {
	f := &fake{}
	cfg := config(t, canaries.GiveUp, f, 1)
	var recorded []byte
	// the record must be on disk before the request leaves, or a kill in flight loses it
	f.onWrite = func() { recorded, _ = os.ReadFile(cfg.StateFile) }

	assert.Equal(t, history.ReportSuccess, run(t, cfg))
	assert.NotEmpty(t, strings.TrimSpace(string(recorded)))

	assert.Equal(t, history.ReportFailure, run(t, cfg), "the outcome of a recorded write is unknown")
	assert.Equal(t, 1, f.writes())
}

func TestGiveUp_WhenTheStateCannotBeWritten_ErrorsWithoutSending(t *testing.T) {
	f := &fake{}
	cfg := config(t, canaries.GiveUp, f, 1)
	cfg.StateFile = filepath.Join(t.TempDir(), "absent", "state")

	_, err := canaries.Run(context.Background(), cfg)

	require.Error(t, err)
	assert.Zero(t, f.writes())
}

func TestPerfect_WhenEffectsAreMissing_SendsOnlyTheMissingNumber(t *testing.T) {
	tests := []struct {
		name     string
		present  int
		expected int
		writes   int
		report   string
	}{
		{name: "none there", expected: 1, writes: 1, report: history.ReportSuccess},
		{name: "all there", present: 1, expected: 1, writes: 0, report: history.ReportSuccess},
		{name: "one of two there", present: 1, expected: 2, writes: 1, report: history.ReportSuccess},
		{name: "one too many", present: 2, expected: 1, writes: 0, report: history.ReportFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake{effects: tt.present}

			report := run(t, config(t, canaries.Perfect, f, tt.expected))

			assert.Equal(t, tt.report, report)
			assert.Equal(t, tt.writes, f.writes())
		})
	}
}

func TestPerfect_WhenARequestIsPending_WaitsBeforeItCounts(t *testing.T) {
	f := &fake{pending: 3}

	run(t, config(t, canaries.Perfect, f, 1))

	require.GreaterOrEqual(t, len(f.calls), 5)
	assert.Equal(t, []string{"pending", "pending", "pending", "pending", "count"}, f.calls[:5])
}

func TestPerfect_WhenTheOutcomeIsUnknown_CountsBeforeItSendsAgain(t *testing.T) {
	f := &fake{script: []string{reset}}

	report := run(t, config(t, canaries.Perfect, f, 1))

	assert.Equal(t, history.ReportSuccess, report)
	assert.Equal(t, 1, f.writes())
	assert.Equal(t, []string{"pending", "count", "write", "pending", "count"}, f.calls)
}

func TestPerfect_WhenEveryWriteIsRefused_GivesUpAndReportsFailure(t *testing.T) {
	f := &fake{script: []string{err500, err500, err500, err500, err500, err500, err500, err500, err500, err500, err500, err500}}

	report := run(t, config(t, canaries.Perfect, f, 1))

	assert.Equal(t, history.ReportFailure, report)
	assert.Equal(t, 10, f.writes(), "bounded, so that a broken service does not hang the run")
}

func TestRun_WhenTheContextEnds_Errors(t *testing.T) {
	f := &fake{pending: 1 << 30}
	cfg := config(t, canaries.Perfect, f, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := canaries.Run(ctx, cfg)

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRun_WhenTheKindIsUnknown_Errors(t *testing.T) {
	_, err := canaries.Run(context.Background(), config(t, "canary-nope", &fake{}, 1))

	require.ErrorIs(t, err, canaries.ErrKind)
}

// a state that cannot be read in full must not read as "not recorded"
func TestGiveUp_WhenALineOfItsStateIsOverTheScannerLimit_ErrorsWithoutSending(t *testing.T) {
	f := &fake{}
	cfg := config(t, canaries.GiveUp, f, 1)
	require.NoError(t, os.WriteFile(cfg.StateFile, []byte(strings.Repeat("x", 70_000)+"\n"), 0o600))

	_, err := canaries.Run(context.Background(), cfg)

	require.ErrorIs(t, err, bufio.ErrTooLong)
	assert.Zero(t, f.writes())
}

func TestPerfect_WhenAControlAnswerIsHuge_DoesNotTakeIt(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			sent.Add(1)
		}
		// valid JSON, two megabytes of it
		_, _ = io.WriteString(w, `{"count":0,"pending":[],"pad":"`+strings.Repeat("x", 2<<20)+`"}`)
	}))
	defer srv.Close()
	cfg := config(t, canaries.Perfect, &fake{}, 1)
	cfg.ServiceURL, cfg.ControlURL = srv.URL, srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := canaries.Run(ctx, cfg)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Zero(t, sent.Load())
}
