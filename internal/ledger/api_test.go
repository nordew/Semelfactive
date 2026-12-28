package ledger

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArm_WhenInputInvalid_Returns400(t *testing.T) {
	r := newRig(t, Config{})
	tests := []struct{ name, body string }{
		{"empty body", ``},
		{"not json", `{`},
		{"trailing data", `{"run_id":"r1","fault":"kill_pre"}{}`},
		{"unknown field", `{"run_id":"r1","fault":"kill_pre","mode":"x"}`},
		{"missing run id", `{"fault":"kill_pre"}`},
		{"missing fault", `{"run_id":"r1"}`},
		{"unknown fault", `{"run_id":"r1","fault":"store_partition"}`},
		{"none is not armable", `{"run_id":"r1","fault":"none"}`},
		{"late without delay", `{"run_id":"r1","fault":"timeout_late"}`},
		{"late negative delay", `{"run_id":"r1","fault":"timeout_late","delay_ms":-1}`},
		{"late delay over cap", `{"run_id":"r1","fault":"timeout_late","delay_ms":3600001}`},
		{"delay on another fault", `{"run_id":"r1","fault":"kill_pre","delay_ms":5}`},
		{"tail without scale", `{"run_id":"r1","fault":"timeout_late_tail","alpha":1,"seed":1}`},
		{"tail without alpha", `{"run_id":"r1","fault":"timeout_late_tail","scale_ms":1,"seed":1}`},
		{"tail without seed", `{"run_id":"r1","fault":"timeout_late_tail","scale_ms":1,"alpha":1}`},
		{"tail parameters on another fault", `{"run_id":"r1","fault":"kill_pre","seed":1}`},
	}
	for _, tt := range tests {
		res := r.controlCall(http.MethodPost, "/control/arm", tt.body)
		require.NoError(t, res.err, tt.name)
		assert.Equal(t, http.StatusBadRequest, res.status, tt.name)
	}

	big := `{"run_id":"` + strings.Repeat("a", maxControlBody) + `","fault":"kill_pre"}`
	res := r.controlCall(http.MethodPost, "/control/arm", big)
	require.NoError(t, res.err)
	assert.Equal(t, http.StatusRequestEntityTooLarge, res.status)
}

func TestArm_WhenRunHasOpenPlan_Returns409UntilReleased(t *testing.T) {
	const body = `{"run_id":"r1","fault":"kill_post"}`
	r := newRig(t, Config{})
	r.arm(body)
	assert.Equal(t, http.StatusConflict, r.controlCall(http.MethodPost, "/control/arm", body).status)

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	assert.Equal(t, http.StatusConflict, r.controlCall(http.MethodPost, "/control/arm", body).status)

	r.release("r1")
	require.NoError(t, await(t, ch).err)
	r.arm(body)
}

func TestBarrier_WhenNotReached_ReportsWhy(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_pre"}`)
	tests := []struct {
		name, query string
		want        int
	}{
		{"missing run id", "", 400},
		{"bad wait", "?run_id=r1&wait_ms=x", 400},
		{"negative wait", "?run_id=r1&wait_ms=-1", 400},
		{"wait over cap", "?run_id=r1&wait_ms=60001", 400},
		{"never armed", "?run_id=nope", 404},
		{"no write yet, no wait", "?run_id=r1", 408},
		{"no write yet", "?run_id=r1&wait_ms=20", 408},
	}
	for _, tt := range tests {
		res := r.controlCall(http.MethodGet, "/control/barrier"+tt.query, "")
		require.NoError(t, res.err, tt.name)
		assert.Equal(t, tt.want, res.status, tt.name)
	}
}

func TestBarrier_WhenReached_DescribesTheHeldRequest(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"kill_post"}`)
	before := time.Now().Add(-time.Second)
	ch := r.chargeAsync(context.Background(), "r1", "o1")
	b := r.awaitBarrier("r1")

	var id string
	require.NoError(t, r.pool.QueryRow(context.Background(), "SELECT request_id::text FROM request_log").Scan(&id))
	assert.Equal(t, "r1", b.RunID)
	assert.Equal(t, id, b.RequestID)
	assert.Equal(t, KillPost, b.Fault)
	assert.Zero(t, b.DelayMS)
	assert.WithinRange(t, b.BarrierAt, before, time.Now().Add(time.Second))

	r.release("r1")
	require.NoError(t, await(t, ch).err)
}

func TestRelease_WhenNothingToRelease_ReportsWhy(t *testing.T) {
	r := newRig(t, Config{})
	release := func(body string) int {
		res := r.controlCall(http.MethodPost, "/control/release", body)
		require.NoError(t, res.err)
		return res.status
	}
	assert.Equal(t, 400, release(``))
	assert.Equal(t, 400, release(`{}`))
	assert.Equal(t, 404, release(`{"run_id":"nope"}`))

	r.arm(`{"run_id":"r1","fault":"kill_post"}`)
	assert.Equal(t, 409, release(`{"run_id":"r1"}`), "barrier not reached")

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	r.release("r1")
	assert.Equal(t, 409, release(`{"run_id":"r1"}`), "already released")
	require.NoError(t, await(t, ch).err)
}

func TestPending_WhenFiltered_ListsOnlyThatRun(t *testing.T) {
	r := newRig(t, Config{})
	assert.Equal(t, []Pending{}, r.pending("r1"))
	r.arm(`{"run_id":"r1","fault":"kill_pre"}`)
	r.arm(`{"run_id":"r2","fault":"kill_post"}`)
	ch1 := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	ch2 := r.chargeAsync(context.Background(), "r2", "o2")
	r.awaitBarrier("r2")

	one := r.pending("r2")
	require.Len(t, one, 1)
	assert.Equal(t, "r2", one[0].RunID)
	assert.Equal(t, KillPost, one[0].Fault)
	assert.Len(t, r.pending(""), 2, "no run id means every run, as quiescence needs")

	r.release("r1")
	r.release("r2")
	await(t, ch1)
	await(t, ch2)
	assert.Equal(t, []Pending{}, r.pending(""))
}

func (r *rig) read(path string) reply {
	r.t.Helper()
	res := r.do(context.Background(), http.MethodGet, r.service.URL+path, "", nil)
	require.NoError(r.t, res.err)
	return res
}

// shifting committed_at into the past ages an effect without sleeping
func (r *rig) age(by time.Duration) {
	r.t.Helper()
	_, err := r.pool.Exec(context.Background(),
		"UPDATE effect SET committed_at = committed_at - make_interval(secs => $1)", by.Seconds())
	require.NoError(r.t, err)
}

func TestRead_WhenImmediate_FindsByBusinessFieldAtOnce(t *testing.T) {
	r := newRig(t, Config{Reads: map[string]ReadPath{"billing": {Mode: ReadImmediate}}})
	res := r.read("/v1/billing/charge?order_id=o1")
	assert.Equal(t, 404, res.status)
	assert.JSONEq(t, `{"found":false,"count":0}`, res.body)

	r.charge(context.Background(), "r1", "o1")
	r.charge(context.Background(), "r1", "o1")
	res = r.read("/v1/billing/charge?order_id=o1")
	assert.Equal(t, 200, res.status)
	assert.JSONEq(t, `{"found":true,"count":2}`, res.body)
	assert.Equal(t, 404, r.read("/v1/billing/charge?order_id=o2").status)
}

func TestRead_WhenServiceNotConfigured_IsImmediate(t *testing.T) {
	r := newRig(t, Config{})
	r.charge(context.Background(), "r1", "o1")
	assert.Equal(t, 200, r.read("/v1/billing/charge?order_id=o1").status)
}

func TestRead_WhenEventual_ShowsEffectOnlyAfterLag(t *testing.T) {
	r := newRig(t, Config{Reads: map[string]ReadPath{"billing": {Mode: ReadEventual, Lag: time.Hour}}})
	r.charge(context.Background(), "r1", "o1")

	assert.Equal(t, 404, r.read("/v1/billing/charge?order_id=o1").status)
	r.age(59 * time.Minute)
	assert.Equal(t, 404, r.read("/v1/billing/charge?order_id=o1").status)
	r.age(time.Minute)
	res := r.read("/v1/billing/charge?order_id=o1")
	assert.Equal(t, 200, res.status)
	assert.JSONEq(t, `{"found":true,"count":1}`, res.body)
}

func TestRead_WhenNone_AnswersNoReadPathPerService(t *testing.T) {
	r := newRig(t, Config{Reads: map[string]ReadPath{"billing": {Mode: ReadNone}}})
	r.charge(context.Background(), "r1", "o1")

	for _, order := range []string{"o1", "absent"} {
		res := r.read("/v1/billing/charge?order_id=" + order)
		assert.Equal(t, 501, res.status)
		assert.JSONEq(t, `{"error":"no read path"}`, res.body)
	}
	assert.Equal(t, 404, r.read("/v1/mail/send?message_ref=m1").status, "other services keep theirs")
}

func TestRead_WhenInputInvalid_Returns400(t *testing.T) {
	r := newRig(t, Config{})
	for _, path := range []string{
		"/v1/nope/charge?order_id=o1",
		"/v1/billing/send?order_id=o1",
		"/v1/billing/charge",
		"/v1/billing/charge?order_id=",
		"/v1/billing/charge?message_ref=o1",
	} {
		assert.Equal(t, 400, r.read(path).status, path)
	}
}

func TestControl_WhenOriginIsForeign_RejectsThePost(t *testing.T) {
	const arm = `{"run_id":"r1","fault":"kill_pre"}`
	r := newRig(t, Config{})
	post := func(header map[string]string) int {
		res := r.do(context.Background(), http.MethodPost, r.control.URL+"/control/arm", arm, header)
		require.NoError(t, res.err)
		return res.status
	}
	assert.Equal(t, 403, post(map[string]string{"Origin": "http://evil.example"}))
	assert.Equal(t, 403, post(map[string]string{"Sec-Fetch-Site": "cross-site"}))
	assert.Equal(t, 404, r.controlCall(http.MethodGet, "/control/barrier?run_id=r1", "").status, "nothing was armed")
	assert.Equal(t, 200, post(nil))
}

func TestArm_WhenPlanCapReached_EvictsOldestClosedElseRefuses(t *testing.T) {
	d := NewDouble(newMemLedger(), Config{})
	defer d.Close()
	arm := func(run string) int {
		return serve(d.ControlHandler(), http.MethodPost, "/control/arm", `{"run_id":"`+run+`","fault":"kill_pre"}`).Code
	}
	barrier := func(run string) int {
		return serve(d.ControlHandler(), http.MethodGet, "/control/barrier?run_id="+run, "").Code
	}
	for i := range maxPlans {
		require.Equal(t, 200, arm(strconv.Itoa(i)))
	}
	assert.Equal(t, 429, arm("over"), "cap reached by open plans")
	assert.Equal(t, 404, barrier("over"))

	// 7 is armed before 3 is closed, so age is the order of arming
	d.finish(d.plan("7"))
	d.finish(d.plan("3"))
	assert.Equal(t, 200, arm("7"), "re-arming a closed run does not grow the map")
	assert.Equal(t, 408, barrier("3"))

	d.finish(d.plan("7"))
	assert.Equal(t, 200, arm("new"))
	assert.Equal(t, 404, barrier("3"), "oldest closed plan is gone")
	assert.Equal(t, 408, barrier("7"), "newer closed plan stays")
}

func TestRunID_WhenNotStorableText_Returns400(t *testing.T) {
	f := &faulty{method: "Settle"} // counts settle calls, fails none
	r := newFaultyRig(t, f)
	// Postgres text holds neither invalid UTF-8 nor NUL
	for name, run := range map[string]string{"invalid utf-8": "r\xff", "invalid utf-8 in the middle": "a\xc3(b"} {
		res := r.charge(context.Background(), run, "o1")
		require.NoError(t, res.err, name)
		assert.Equal(t, 400, res.status, name)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/control/arm", "{\"run_id\":\"r\xff\",\"fault\":\"kill_pre\"}"},
		{http.MethodPost, "/control/arm", `{"run_id":"r\u0000","fault":"kill_pre"}`},
		{http.MethodPost, "/control/release", "{\"run_id\":\"r\xff\"}"},
		{http.MethodPost, "/control/release", `{"run_id":"r\u0000"}`},
		{http.MethodGet, "/control/barrier?run_id=r%ff", ""},
		{http.MethodGet, "/control/barrier?run_id=r%00", ""},
		{http.MethodGet, "/control/pending?run_id=r%ff", ""},
		{http.MethodGet, "/control/pending?run_id=r%00", ""},
	} {
		res := r.controlCall(c.method, c.path, c.body)
		require.NoError(t, res.err)
		assert.Equal(t, 400, res.status, "%s %s %q", c.method, c.path, c.body)
	}
	assert.Empty(t, r.log())
	assert.Zero(t, f.count(), "nothing to settle or retry")

	res := r.charge(context.Background(), "r-\u00e9", "o1")
	require.NoError(t, res.err)
	assert.Equal(t, 200, res.status, "valid non ASCII stays accepted")
}

func TestBusinessKey_WhenItHoldsNUL_Returns400AndLeavesPlanArmed(t *testing.T) {
	r := newRig(t, Config{})
	r.arm(`{"run_id":"r1","fault":"http500_post"}`)
	res := r.do(context.Background(), http.MethodPost, r.service.URL+"/v1/billing/charge", `{"order_id":"a\u0000b"}`,
		map[string]string{"X-Run-Id": "r1"})
	require.NoError(t, res.err)
	assert.Equal(t, 400, res.status)
	assert.Empty(t, r.log())

	ch := r.chargeAsync(context.Background(), "r1", "o1")
	r.awaitBarrier("r1")
	r.release("r1")
	assert.Equal(t, 500, await(t, ch).status, "the next valid write gets the fault")

	for _, key := range []string{"a%00b", "a%ffb"} {
		assert.Equal(t, 400, r.read("/v1/billing/charge?order_id="+key).status, key)
	}
}
