package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errInjected = errors.New("injected ledger failure")

// faulty fails one method of the real store
type faulty struct {
	Ledger
	method string
	skip   int  // calls that succeed first
	times  int  // calls that fail after those
	lands  bool // the write happens although the call reports an error

	mu    sync.Mutex
	calls int
}

func (f *faulty) call(method string, op func() error) error {
	if method != f.method {
		return op()
	}
	f.mu.Lock()
	n := f.calls
	f.calls++
	f.mu.Unlock()
	if n < f.skip || n >= f.skip+f.times {
		return op()
	}
	if f.lands {
		if err := op(); err != nil {
			return err
		}
	}
	return errInjected
}

func (f *faulty) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *faulty) Receive(ctx context.Context, r Request) error {
	return f.call("Receive", func() error { return f.Ledger.Receive(ctx, r) })
}

func (f *faulty) Commit(ctx context.Context, e Effect) error {
	return f.call("Commit", func() error { return f.Ledger.Commit(ctx, e) })
}

func (f *faulty) MarkBarrier(ctx context.Context, id string, at time.Time) error {
	return f.call("MarkBarrier", func() error { return f.Ledger.MarkBarrier(ctx, id, at) })
}

func (f *faulty) MarkReleased(ctx context.Context, id string, at time.Time) error {
	return f.call("MarkReleased", func() error { return f.Ledger.MarkReleased(ctx, id, at) })
}

func (f *faulty) Settle(ctx context.Context, req Request) error {
	return f.call("Settle", func() error { return f.Ledger.Settle(ctx, req) })
}

func newFaultyRig(t *testing.T, f *faulty) *rig {
	t.Helper()
	return newRigWith(t, Config{}, func(l Ledger) Ledger {
		f.Ledger = l
		return f
	})
}

func (r *rig) outcomes() []string {
	r.t.Helper()
	out := []string{}
	for _, row := range r.log() {
		out = append(out, row.Outcome)
	}
	return out
}

func TestWrite_WhenReceiveFailsAfterRecording_LeavesNothingPending(t *testing.T) {
	r := newFaultyRig(t, &faulty{method: "Receive", times: 1, lands: true})
	res := r.charge(context.Background(), "r1", "o1")
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusInternalServerError, res.status)
	assert.Zero(t, r.effects("o1"))
	assert.Equal(t, []string{"dropped"}, r.outcomes())
}

func TestWrite_WhenSettleFailsSeveralTimes_RetriesUntilSettled(t *testing.T) {
	const failures = 3
	synctest.Test(t, func(t *testing.T) {
		m := newMemLedger()
		f := &faulty{Ledger: m, method: "Settle", times: failures}
		d := NewDouble(f, Config{})
		defer d.Close()
		assert.Equal(t, 500, serve(d.ServiceHandler(), http.MethodPost, "/v1/billing/charge", `{"order_id":"o1"}`).Code)

		time.Sleep(time.Minute)
		synctest.Wait()
		effects, outcomes := m.state()
		assert.Equal(t, 1, effects)
		assert.Equal(t, []string{"committed"}, outcomes)
		require.Equal(t, failures+1, f.count())

		// a retry that went on after its success would try again within one backoff
		time.Sleep(10 * maxRetryBackoff)
		synctest.Wait()
		assert.Equal(t, failures+1, f.count(), "no attempt after the one that worked")
	})
}

func (r *rig) errorOps(run string) []string {
	r.t.Helper()
	res := r.controlCall(http.MethodGet, "/control/pending?run_id="+run, "")
	require.NoError(r.t, res.err)
	require.Equal(r.t, http.StatusOK, res.status, res.body)
	var out struct {
		Errors []LedgerError `json:"errors"`
	}
	require.NoError(r.t, json.Unmarshal([]byte(res.body), &out))
	ops := []string{}
	for _, e := range out.Errors {
		assert.Equal(r.t, run, e.RunID)
		assert.NotEmpty(r.t, e.RequestID)
		assert.Contains(r.t, e.Error, errInjected.Error())
		ops = append(ops, e.Op)
	}
	return ops
}

// reply status 0 stands for a reset connection
func TestWrite_WhenOneLedgerCallFails_RepliesRecordsAndReportsIt(t *testing.T) {
	const (
		late = `{"run_id":"r1","fault":"timeout_late","delay_ms":1}`
		tail = `{"run_id":"r1","fault":"timeout_late_tail","scale_ms":1,"alpha":1000,"seed":1}`
		post = `{"run_id":"r1","fault":"kill_post"}`
		cut  = `{"run_id":"r1","fault":"timeout_post"}`
		twin = `{"run_id":"r1","fault":"duplicate_delivery"}`
	)
	tests := []struct {
		name     string
		arm      string
		method   string
		skip     int
		release  bool // the fault reaches its barrier
		status   int
		effects  int
		outcomes []string
		op       string
	}{
		{name: "receive", method: "Receive", status: 500, outcomes: []string{"dropped"}, op: "receive"},
		{name: "commit", method: "Commit", status: 500, outcomes: []string{"dropped"}, op: "commit"},
		{name: "settle", method: "Settle", status: 500, effects: 1, outcomes: []string{"committed"}, op: "settle"},
		{name: "kill_post commit", arm: post, method: "Commit", status: 500, outcomes: []string{"dropped"}, op: "commit"},
		{name: "kill_post barrier", arm: post, method: "MarkBarrier", effects: 1, outcomes: []string{"committed"}, op: "mark_barrier"},
		{name: "kill_post released", arm: post, method: "MarkReleased", release: true, status: 200, effects: 1, outcomes: []string{"committed"}, op: "mark_released"},
		{name: "timeout_post released", arm: cut, method: "MarkReleased", release: true, effects: 1, outcomes: []string{"committed"}, op: "mark_released"},
		{name: "late barrier", arm: late, method: "MarkBarrier", outcomes: []string{"dropped"}, op: "mark_barrier"},
		{name: "late released still commits", arm: late, method: "MarkReleased", release: true, status: 200, effects: 1, outcomes: []string{"committed"}, op: "mark_released"},
		{name: "tail released still commits", arm: tail, method: "MarkReleased", release: true, status: 200, effects: 1, outcomes: []string{"committed"}, op: "mark_released"},
		{name: "late commit", arm: late, method: "Commit", release: true, status: 500, outcomes: []string{"dropped"}, op: "commit"},
		{name: "second delivery receive", arm: twin, method: "Receive", skip: 1, status: 500, effects: 1, outcomes: []string{"committed", "dropped"}, op: "receive"},
		{name: "second delivery commit", arm: twin, method: "Commit", skip: 1, status: 500, effects: 1, outcomes: []string{"committed", "dropped"}, op: "commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFaultyRig(t, &faulty{method: tt.method, skip: tt.skip, times: 1})
			if tt.arm != "" {
				r.arm(tt.arm)
			}
			ch := r.chargeAsync(context.Background(), "r1", "o1")
			if tt.release {
				r.awaitBarrier("r1")
				r.release("r1")
			}
			res := await(t, ch)
			if tt.status == 0 {
				assertConnectionCut(t, res)
			} else {
				require.NoError(t, res.err)
				assert.Equal(t, tt.status, res.status, res.body)
			}
			r.settled("r1")
			assert.Equal(t, tt.effects, r.effects("o1"))
			assert.Equal(t, tt.outcomes, r.outcomes())
			assert.Equal(t, []string{tt.op}, r.errorOps("r1"))
			assert.Empty(t, r.errorOps("other"), "errors are per run")
		})
	}
}

func TestPending_WhenNoLedgerCallFailed_ReportsAnEmptyErrorList(t *testing.T) {
	r := newRig(t, Config{})
	r.charge(context.Background(), "r1", "o1")
	res := r.controlCall(http.MethodGet, "/control/pending", "")
	assert.JSONEq(t, `{"pending":[],"errors":[]}`, res.body)
}

func TestPending_WhenErrorsExceedTheBound_KeepsTheNewest(t *testing.T) {
	d := NewDouble(newMemLedger(), Config{})
	defer d.Close()
	for i := range maxErrors + 1 {
		d.record(Request{RunID: "r1", ID: strconv.Itoa(i)}, "commit", errInjected)
	}
	got := d.errorsFor("")
	require.Len(t, got, maxErrors)
	assert.Equal(t, "1", got[0].RequestID)
	assert.Equal(t, strconv.Itoa(maxErrors), got[maxErrors-1].RequestID)
}

func TestClose_WhenSettleKeepsFailing_StopsRetrying(t *testing.T) {
	f := &faulty{method: "Settle", times: 1 << 30}
	r := newFaultyRig(t, f)
	r.charge(context.Background(), "r1", "o1")
	require.Eventually(t, func() bool { return f.count() >= 2 }, 5*time.Second, 10*time.Millisecond)

	r.double.Close()
	after := f.count()
	// longer than the longest backoff reached by now
	time.Sleep(time.Second)
	assert.Equal(t, after, f.count())
	assert.Equal(t, []string{"pending"}, r.outcomes(), "left for the next start")
}
