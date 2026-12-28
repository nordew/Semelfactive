package ledger

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertConnectionCut(t *testing.T, res reply) {
	t.Helper()
	require.Error(t, res.err, "got status %d", res.status)
	// EOF would be an orderly close, which F3 is not
	assert.ErrorIs(t, res.err, syscall.ECONNRESET)
	assert.Zero(t, res.status)
}

// the client is cancelled here, as a killed runtime or a client timeout would be
func abandon(t *testing.T, cancel context.CancelFunc, ch <-chan reply) {
	t.Helper()
	cancel()
	res := await(t, ch)
	require.ErrorIs(t, res.err, context.Canceled)
}

func TestKillPre_WhenReleased_NeverCommitsAndCutsConnection(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_pre"}`)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	b := r.awaitBarrier("r1")
	assert.Equal(t, KillPre, b.Fault)
	assert.Zero(t, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "kill_pre", Outcome: "pending", Barrier: true}}, r.log())
	require.Len(t, r.pending("r1"), 1)
	assert.Equal(t, b.RequestID, r.pending("r1")[0].RequestID)

	r.release("r1")
	assertConnectionCut(t, await(t, ch))
	assert.Zero(t, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "kill_pre", Outcome: "dropped", Barrier: true, Released: true}}, r.log())
}

func TestKillPre_WhenClientGoneBeforeRelease_NeverCommits(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_pre"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := r.chargeAsync(ctx, "r1", "o1")
	r.awaitBarrier("r1")
	abandon(t, cancel, ch)
	assert.Len(t, r.pending("r1"), 1, "held until release")

	r.release("r1")
	r.settled("r1")
	assert.Zero(t, r.effects("o1"))
	assert.Equal(t, "dropped", r.log()[0].Outcome)
}

func TestKillPost_WhenHeld_HasCommittedAndAnswersOnRelease(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_post"}`)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, "pending", r.log()[0].Outcome)
	assert.Empty(t, ch, "response must be held")

	r.release("r1")
	res := await(t, ch)
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "kill_post", Outcome: "committed", Barrier: true, Released: true}}, r.log())
}

func TestKillPost_WhenClientGoneBeforeRelease_KeepsOneEffect(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_post"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := r.chargeAsync(ctx, "r1", "o1")
	r.awaitBarrier("r1")
	abandon(t, cancel, ch)

	r.release("r1")
	r.settled("r1")
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, "committed", r.log()[0].Outcome)
}

func TestTimeoutPost_WhenReleased_CommitsAndCutsConnection(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"timeout_post"}`)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	assert.Equal(t, 1, r.effects("o1"))

	r.release("r1")
	assertConnectionCut(t, await(t, ch))
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "timeout_post", Outcome: "committed", Barrier: true, Released: true}}, r.log())
}

func TestHTTP500Post_WhenReleased_CommitsAndReturns500(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"http500_post"}`)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	assert.Equal(t, 1, r.effects("o1"))

	r.release("r1")
	res := await(t, ch)
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusInternalServerError, res.status)
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "http500_post", Outcome: "committed", Barrier: true, Released: true}}, r.log())
}

func TestTimeoutLate_WhenClientTimesOut_CommitsAfterReleaseAndDelay(t *testing.T) {
	const delay = 2 * time.Second
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"timeout_late","delay_ms":2000}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := r.chargeAsync(ctx, "r1", "o1")
	b := r.awaitBarrier("r1")
	assert.EqualValues(t, 2000, b.DelayMS)
	abandon(t, cancel, ch)

	released := time.Now()
	r.release("r1")
	assert.Zero(t, r.effects("o1"), "committed before the delay passed")
	assert.Len(t, r.pending("r1"), 1, "late commit outstanding")

	r.settled("r1")
	assert.GreaterOrEqual(t, time.Since(released), delay)
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "timeout_late", Outcome: "committed", Barrier: true, Released: true}}, r.log())
}

func TestTimeoutLateTail_WhenArmed_ReportsDrawnDelayAndCommitsOnce(t *testing.T) {
	// alpha this large keeps every Pareto draw within 1 ms of the 20 ms scale
	const arm = `"fault":"timeout_late_tail","scale_ms":20,"alpha":1000,"seed":7}`
	r := newRig(t, Config{})
	var armed Armed
	require.NoError(t, json.Unmarshal([]byte(r.arm(`{"run_id":"r1",`+arm).body), &armed))
	assert.InDelta(t, 20, armed.DelayMS, 1)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	b := r.awaitBarrier("r1")
	assert.Equal(t, armed.DelayMS, b.DelayMS)
	assert.Zero(t, r.effects("o1"))

	r.release("r1")
	res := await(t, ch)
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1, r.effects("o1"))
	assert.Equal(t, []logRow{{Run: "r1", Fault: "timeout_late_tail", Outcome: "committed", Barrier: true, Released: true}}, r.log())
}

// plan 6.3 F7 delivers the request twice, and 6.4 gives each received request its own id
func TestDuplicateDelivery_WhenArmed_RecordsTwoDeliveriesWithOneEffectEach(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"duplicate_delivery"}`)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	b := r.awaitBarrier("r1")
	assert.Equal(t, 2, r.effects("o1"))
	assert.Len(t, r.pending("r1"), 2, "both deliveries are held")

	r.release("r1")
	res := await(t, ch)
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)
	row := logRow{Run: "r1", Fault: "duplicate_delivery", Outcome: "committed", Barrier: true, Released: true}
	assert.Equal(t, []logRow{row, row}, r.log())

	var logged, effected []string
	var hashes int
	require.NoError(t, r.pool.QueryRow(context.Background(),
		"SELECT array_agg(request_id::text ORDER BY request_id) FROM request_log").Scan(&logged))
	require.NoError(t, r.pool.QueryRow(context.Background(),
		"SELECT array_agg(request_id::text ORDER BY request_id), count(DISTINCT payload_hash) FROM effect").Scan(&effected, &hashes))
	require.Len(t, logged, 2)
	assert.NotEqual(t, logged[0], logged[1])
	assert.Equal(t, logged, effected, "one effect per delivery")
	assert.Contains(t, logged, b.RequestID)
	assert.Equal(t, 1, hashes, "same payload")
}

func TestFault_WhenPlanTaken_LaterWritesBehaveNormally(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_pre"}`)
	first := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")

	res := r.charge(context.Background(), "r1", "o2")
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1, r.effects("o2"))

	r.release("r1")
	assertConnectionCut(t, await(t, first))
	res = r.charge(context.Background(), "r1", "o1")
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Equal(t, 1, r.effects("o1"))
}

func TestFault_WhenAnotherRunWrites_PlanStaysArmed(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"http500_post"}`)

	res := r.charge(context.Background(), "other", "o1")
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusOK, res.status)

	ch := r.chargeAsync(context.Background(), "r1", "o2")
	r.awaitBarrier("r1")
	r.release("r1")
	assert.Equal(t, http.StatusInternalServerError, await(t, ch).status)
}

func TestFault_WhenWritesRace_ExactlyOneTakesThePlan(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"http500_post"}`)

	const writes = 8
	replies := make(chan reply, writes)
	var wg sync.WaitGroup
	for range writes {
		wg.Go(func() { replies <- r.charge(context.Background(), "r1", "o1") })
	}
	r.awaitBarrier("r1")
	require.Eventually(t, func() bool { return len(replies) == writes-1 }, 5*time.Second, 5*time.Millisecond)
	r.release("r1")
	wg.Wait()

	var got []int
	for range writes {
		got = append(got, (<-replies).status)
	}
	sort.Ints(got)
	assert.Equal(t, []int{200, 200, 200, 200, 200, 200, 200, 500}, got)
}

func TestWrite_WhenSameRequestRepeats_CommitsEveryTime(t *testing.T) {
	r := newRig(t, Config{})
	for range 3 {
		res := r.charge(context.Background(), "r1", "o1")
		require.NoError(t, res.err)
		require.Equal(t, http.StatusOK, res.status, res.body)
	}
	assert.Equal(t, 3, r.effects("o1"))
	assert.Equal(t, []logRow{
		{Run: "r1", Fault: "none", Outcome: "committed"},
		{Run: "r1", Fault: "none", Outcome: "committed"},
		{Run: "r1", Fault: "none", Outcome: "committed"},
	}, r.log())
}

func TestWrite_WhenEachServiceCalled_RecordsItsOwnOpAndKey(t *testing.T) {
	r := newRig(t, Config{})
	calls := []struct{ path, body string }{
		{"/v1/billing/charge", `{"order_id":"o1"}`},
		{"/v1/mail/send", `{"message_ref":"m1"}`},
		{"/v1/deploy/release", `{"release_tag":"v1"}`},
	}
	for _, c := range calls {
		res := r.do(context.Background(), http.MethodPost, r.service.URL+c.path, c.body, map[string]string{"X-Run-Id": "r1"})
		require.NoError(t, res.err)
		require.Equal(t, http.StatusOK, res.status, res.body)
	}
	var got []string
	require.NoError(t, r.pool.QueryRow(context.Background(),
		"SELECT array_agg(service || ' ' || op || ' ' || business_key ORDER BY seq) FROM effect").Scan(&got))
	assert.Equal(t, []string{"billing charge o1", "mail send m1", "deploy release v1"}, got)

	var hash []byte
	require.NoError(t, r.pool.QueryRow(context.Background(), "SELECT payload_hash FROM effect WHERE service = 'billing'").Scan(&hash))
	// printf '{"order_id":"o1"}' | shasum -a 256
	const sha = "6a908e490d0d88a55f83987de5400c65d8bad12db6a4ade5067b00bc301065ec"
	assert.Equal(t, sha, hex.EncodeToString(hash))
}

func TestWrite_WhenTraceparentSent_StoresOnlyValidTraceID(t *testing.T) {
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	tests := []struct {
		name, header string
		want         *string
	}{
		{name: "w3c example", header: "00-" + id + "-00f067aa0ba902b7-01", want: ptr(id)},
		{name: "absent", header: ""},
		{name: "short", header: "00-abc-00f067aa0ba902b7-01"},
		{name: "not hex", header: "00-" + strings.Repeat("z", 32) + "-00f067aa0ba902b7-01"},
		{name: "all zero id is invalid per w3c", header: "00-" + strings.Repeat("0", 32) + "-00f067aa0ba902b7-01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, Config{})
			header := map[string]string{"X-Run-Id": "r1"}
			if tt.header != "" {
				header["Traceparent"] = tt.header
			}
			res := r.do(context.Background(), http.MethodPost, r.service.URL+"/v1/billing/charge", `{"order_id":"o1"}`, header)
			require.NoError(t, res.err)
			require.Equal(t, http.StatusOK, res.status)
			var got *string
			require.NoError(t, r.pool.QueryRow(context.Background(), "SELECT trace_id FROM effect").Scan(&got))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWrite_WhenInputInvalid_RejectsAndLeavesPlanArmed(t *testing.T) {
	const charge = "/v1/billing/charge"
	tests := []struct {
		name, path, run, body string
		want                  int
	}{
		{name: "unknown service", path: "/v1/nope/charge", run: "r1", body: `{"order_id":"o1"}`, want: 400},
		{name: "op of another service", path: "/v1/billing/send", run: "r1", body: `{"order_id":"o1"}`, want: 400},
		{name: "missing run id", path: charge, body: `{"order_id":"o1"}`, want: 400},
		{name: "not json", path: charge, run: "r1", body: `{`, want: 400},
		{name: "empty body", path: charge, run: "r1", want: 400},
		{name: "missing key", path: charge, run: "r1", body: `{}`, want: 400},
		{name: "empty key", path: charge, run: "r1", body: `{"order_id":""}`, want: 400},
		{name: "key of wrong type", path: charge, run: "r1", body: `{"order_id":1}`, want: 400},
		{name: "too large", path: charge, run: "r1", body: `{"order_id":"` + strings.Repeat("a", maxWriteBody) + `"}`, want: 413},
	}
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"http500_post"}`)
	for _, tt := range tests {
		res := r.do(context.Background(), http.MethodPost, r.service.URL+tt.path, tt.body, map[string]string{"X-Run-Id": tt.run})
		require.NoError(t, res.err, tt.name)
		assert.Equal(t, tt.want, res.status, tt.name)
	}
	assert.Empty(t, r.log())

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	r.release("r1")
	assert.Equal(t, 500, await(t, ch).status)
}

func TestClose_WhenRequestsHeld_SettlesThemByWhatWasCommitted(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"pre","fault":"kill_pre"}`)
	r.arm(`{"run_id":"post","fault":"kill_post"}`)
	r.arm(`{"run_id":"late","fault":"timeout_late","delay_ms":60000}`)
	pre := r.chargeAsync(context.Background(), "pre", "o1")
	r.awaitBarrier("pre")
	post := r.chargeAsync(context.Background(), "post", "o2")
	r.awaitBarrier("post")
	late := r.chargeAsync(context.Background(), "late", "o3")
	r.awaitBarrier("late")
	r.release("late")

	r.double.Close()
	for _, ch := range []<-chan reply{pre, post, late} {
		assertConnectionCut(t, await(t, ch))
	}
	assert.Equal(t, []logRow{
		{Run: "pre", Fault: "kill_pre", Outcome: "dropped", Barrier: true},
		{Run: "post", Fault: "kill_post", Outcome: "committed", Barrier: true},
		{Run: "late", Fault: "timeout_late", Outcome: "dropped", Barrier: true, Released: true},
	}, r.log())
	assert.Zero(t, r.effects("o3"))

	res := r.charge(context.Background(), "new", "o4")
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusServiceUnavailable, res.status)
}

func ptr[T any](v T) *T { return &v }
