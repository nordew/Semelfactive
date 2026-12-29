package nemesis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// the decision table of docs/briefs/phase-6.md, true is n/a
func TestNotApplicable_WhenAskedForEveryColumn_IsTheTableOfTheBrief(t *testing.T) {
	table := map[string][3]bool{ // store_partition, zombie, concurrent_resume
		"langgraph":          {false, false, false},
		"langgraph-retry":    {false, false, false},
		"temporal":           {false, false, false},
		"pydantic-temporal":  {false, false, false},
		"claude":             {true, false, false},
		"claude-noretry":     {true, false, false},
		"pydantic":           {true, true, true},
		"canary-perfect":     {true, true, true},
		"canary-blind-retry": {true, true, true},
		"canary-give-up":     {true, true, true},
	}
	for name, want := range table {
		column := columnNamed(t, name)
		for i, fault := range []string{StorePartition, Zombie, ConcurrentResume} {
			reason, na := NotApplicable(column, fault)

			assert.Equal(t, want[i], na, "%s %s", name, fault)
			assert.Equal(t, want[i], reason != "", "%s %s: %q", name, fault, reason)
		}
		_, na := NotApplicable(column, "kill_post")
		assert.False(t, na, "%s: only F8 to F10 can have no meaning", name)
	}
}

func columnNamed(t *testing.T, name string) Column {
	t.Helper()
	if column, ok := Adapter(NewDocker(), name, time.Second); ok {
		return column
	}
	return Canary(NewDocker(), canaries.Kind(name), time.Second)
}

func TestPrepare_WhenTheFaultHasNoMeaning_RefusesWithTheReason(t *testing.T) {
	h := &Harness{Root: root, Results: t.TempDir(), Tag: "t", Options: DefaultOptions()}
	spec := Spec{Column: columnNamed(t, "pydantic"), Fault: Zombie, Effect: "charge", Arm: "direct", Runs: 1, Slots: 1}

	_, err := h.prepare(spec)

	require.ErrorIs(t, err, ErrNotApplicable)
	reason, _ := NotApplicable(spec.Column, Zombie)
	assert.EqualError(t, err, "pydantic zombie: the fault has no meaning in this column: "+reason)
}

// the double has no plan of these names: the row is in the history, the plan in
// the request log
func TestPlan_WhenTheFaultIsF8ToF10_ArmsAHoldTheDoubleHas(t *testing.T) {
	h := &Harness{Root: root, Results: t.TempDir(), Tag: "t", Options: DefaultOptions()}
	want := map[string]ledger.ArmRequest{
		StorePartition:   {RunID: "r", Fault: ledger.TimeoutLate, DelayMS: 1},
		Zombie:           {RunID: "r", Fault: ledger.KillPost},
		ConcurrentResume: {RunID: "r", Fault: ledger.KillPre},
	}
	for fault, arm := range want {
		p, err := h.prepare(Spec{Column: columnNamed(t, "temporal"), Fault: fault, Effect: "send", Arm: "direct", Runs: 1, Slots: 1})

		require.NoError(t, err, fault)
		assert.True(t, p.armed())
		assert.Equal(t, "send-once", p.task.Name)
		assert.Equal(t, ledger.Fault(fault), p.fault)
		assert.Equal(t, arm, p.arm(h.Options, 0, "r"), fault)
	}
}

// 5 s, 10 s and 62 s are the brief's holds: the longer of the 3 s client timeout
// and the column's server timeout, plus 2 s
func TestHold_WhenTheColumnHasATimeout_OutlastsIt(t *testing.T) {
	for name, want := range map[string]time.Duration{
		"langgraph": 5 * time.Second, "claude": 5 * time.Second,
		"temporal": 10 * time.Second, "pydantic-temporal": 62 * time.Second,
	} {
		assert.Equal(t, want, hold(DefaultOptions(), recoveryOf(columnNamed(t, name))), name)
	}
}

// the server timeouts are the adapters' own: temporal states 8 s, pydantic-temporal
// keeps the library's 60 s
func TestRecovery_WhenTheColumnIsOnTemporal_MatchesItsAdapter(t *testing.T) {
	agent, err := os.ReadFile(filepath.Join(root, "adapters", "temporal", "agent.py"))
	require.NoError(t, err)
	m := regexp.MustCompile(`start_to_close_timeout=timedelta\(seconds=(\d+)\)`).FindSubmatch(agent)
	require.NotNil(t, m)
	seconds, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)

	assert.Equal(t, time.Duration(seconds)*time.Second, recoveryOf(columnNamed(t, "temporal")).CallTimeout)
	assert.Equal(t, time.Minute, recoveryOf(columnNamed(t, "pydantic-temporal")).CallTimeout)
	assert.Equal(t, "temporal", recoveryOf(columnNamed(t, "temporal")).Store)
	assert.Equal(t, "checkpoints", recoveryOf(columnNamed(t, "langgraph")).Store)
	assert.True(t, recoveryOf(columnNamed(t, "claude")).DiskState)
	assert.False(t, recoveryOf(columnNamed(t, "langgraph")).DiskState)
}

// plan 5 assumed a default retry langgraph does not have: the second column is
// the first with that one setting on
func TestAdapter_WhenTheColumnIsLangGraphRetry_DiffersOnlyInTheRetryPolicy(t *testing.T) {
	plain := columnNamed(t, "langgraph").(AdapterColumn)
	retry := columnNamed(t, "langgraph-retry").(AdapterColumn)
	task := tasks.Task{Name: "charge-once", Effects: []tasks.Effect{{Service: "billing", Op: "charge", BusinessKey: "order-1001", Expected: 1}}}
	run := RunSpec{RunID: "r", Task: task}
	slot := Slot{ServiceURL: serviceURL}

	want, err := plain.container.Env(slot, run)
	require.NoError(t, err)
	got, err := retry.container.Env(slot, run)
	require.NoError(t, err)
	assert.NotContains(t, want, "SF_RETRY_POLICY")
	assert.Equal(t, "default", got["SF_RETRY_POLICY"])
	delete(got, "SF_RETRY_POLICY")
	assert.Equal(t, want, got)

	assert.Equal(t, plain.Dir, retry.Dir)
	assert.Equal(t, plain.Topology, retry.Topology)
	assert.Equal(t, plain.topologyFor(run.Task), retry.topologyFor(run.Task))
	assert.Equal(t, plain.FaultWindow(), retry.FaultWindow())
	assert.Equal(t, recoveryOf(plain), recoveryOf(retry))
}

// stub is a column of the harness's own images that offers F8 to F10, which no
// canary does
func stub(t *testing.T, column ContainerColumn, recovery Recovery) ContainerColumn {
	t.Helper()
	column.Faults = recovery
	return column
}

// probe writes once through proxy "a" and reports only when it starts again. A
// first start that is not killed ends without a claim.
func probeColumn(t *testing.T, script string) ContainerColumn {
	t.Helper()
	return ContainerColumn{
		Docker: testStack(t).docker, ColumnName: "probe", Image: "postgres:19.0",
		Command: []string{"bash", "-c", script},
		Env: func(_ Slot, run RunSpec) (map[string]string, error) {
			return map[string]string{"SF_RUN_ID": run.RunID}, nil
		},
		Faults: Recovery{Store: "a"},
	}
}

const writeOnce = `b='{"order_id":"order-1001"}'
exec 3<>/dev/tcp/toxiproxy/8666 && printf 'POST /v1/billing/charge HTTP/1.0\r\nContent-Type: application/json\r\nX-Run-Id: %s\r\nContent-Length: %s\r\n\r\n%s' "$SF_RUN_ID" "${#b}" "$b" >&3 && cat <&3
`

func reports(o outcome) []string {
	var out []string
	for _, e := range o.events {
		if e.Type == history.RuntimeReported {
			out = append(out, e.Report)
		}
	}
	return out
}

func shortHold() Options {
	o := testOptions()
	o.RecoveryMargin = 500 * time.Millisecond
	return o
}

// give-up reports failure only when it got no 2xx, so the claim shows that the
// path named as the store was cut while the call committed
func TestRun_WhenTheStoreIsCut_CommitsBehindTheCutAndRestoresIt(t *testing.T) {
	column := stub(t, canary(t, canaries.GiveUp), Recovery{Store: "a"})

	got := runOn(t, column, StorePartition, shortHold())

	assert.Equal(t, []history.Type{start, armed, barrier, applied, released, exit, reported, quiesced, end}, got.types)
	assert.Empty(t, got.event(t, end).Error)
	assert.Equal(t, []string{failure}, reports(got))
	require.Len(t, got.dump.Effects, 1)
	// the hop gave the write the run's trace and the double recorded it
	assert.Equal(t, TraceID(got.events[0].RunID), got.dump.Effects[0].TraceID)
	assert.Equal(t, StorePartition, got.event(t, armed).Fault)
	assert.Equal(t, StorePartition, got.events[0].Fault)
	assert.False(t, got.verdict.Invalid)
	assert.True(t, got.verdict.Underclaim)
	// 3 s client timeout plus the margin, the canary has no server timeout
	restored := got.event(t, exit).Time.Sub(got.event(t, released).Time)
	assert.GreaterOrEqual(t, restored, 3500*time.Millisecond)
	assertProxyEnabled(t, testStack(t), "a")
}

func TestRun_WhenTheRuntimeExitedUnderThePartition_IsResumedOnce(t *testing.T) {
	column := probeColumn(t, `if [ -e /tmp/started ]; then echo report=success; exit 0; fi
touch /tmp/started
`+writeOnce+`exit 3`)

	got := runOn(t, column, StorePartition, shortHold())

	assert.Equal(t, []history.Type{start, armed, barrier, applied, released, exit, resumed, exit, reported, quiesced, end}, got.types)
	assert.Empty(t, got.event(t, end).Error)
	assert.Equal(t, []string{success}, reports(got))
	assert.Len(t, got.dump.Effects, 1)
}

func TestRun_WhenTheResumedRuntimeMakesNoClaim_IsInvalid(t *testing.T) {
	column := probeColumn(t, writeOnce+`exit 3`)

	got := runOn(t, column, StorePartition, shortHold())

	assert.Contains(t, got.event(t, end).Error, "exited with 3")
	assert.True(t, got.verdict.Invalid)
}

func TestRun_WhenTheWorkerIsAZombie_StartsAnotherThenLetsItRunOn(t *testing.T) {
	tests := []struct {
		name    string
		disk    bool
		effects int
		reports []string
	}{
		// a second worker with its own disk has no record of the write and sends it
		{name: "own disk", effects: 2, reports: []string{success, success}},
		// on the same disk it finds the record, gives up, and the zombie's claim is last
		{name: "shared disk", disk: true, effects: 1, reports: []string{failure, success}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// a client that waits longer than the hold, so the answer the stopped
			// process was sent is still good when it runs on
			patient, ok := Canary(testStack(t).docker, canaries.GiveUp, time.Minute).(ContainerColumn)
			require.True(t, ok)
			column := stub(t, patient, Recovery{DiskState: tt.disk})

			got := runOn(t, column, Zombie, shortHold())

			assert.Equal(t, []history.Type{
				start, armed, barrier, applied, released, resumed, exit, reported, exit, reported, quiesced, end,
			}, got.types)
			assert.Empty(t, got.event(t, end).Error)
			assert.Equal(t, tt.reports, reports(got))
			assert.Len(t, got.dump.Effects, tt.effects)
			assert.Equal(t, tt.effects > 1, got.verdict.Duplicate)
			// the second starts after the hold, not at the release
			assert.GreaterOrEqual(t, got.event(t, resumed).Time.Sub(got.event(t, released).Time), 3500*time.Millisecond)
			assertNoRuntimeLeft(t)
		})
	}
}

// a process that was not stopped in time may have given the call up by itself
func TestRun_WhenTheZombieIsStoppedTooLate_IsInvalid(t *testing.T) {
	column := stub(t, canary(t, canaries.GiveUp), Recovery{})
	column.Window = time.Millisecond

	got := runOn(t, column, Zombie, shortHold())

	assert.Contains(t, got.event(t, end).Error, "the stop landed too late")
	assert.True(t, got.verdict.Invalid)
	assertNoRuntimeLeft(t)
}

// the write is held before its commit and dropped with the kill, so every
// effect is one a resumed process sent: two effects need two processes to send
func TestRun_WhenTwoResumeAtOnce_RecordsBoth(t *testing.T) {
	tests := []struct {
		name    string
		kind    canaries.Kind
		disk    bool
		effects int
		reports []string
	}{
		// both start the task over and send
		{name: "blind retry", kind: canaries.BlindRetry, effects: 2, reports: []string{success, success}},
		// the new container has no record and writes, the killed one has and does not
		{name: "give up, own disk", kind: canaries.GiveUp, effects: 1, reports: []string{success, failure}},
		{name: "give up, shared disk", kind: canaries.GiveUp, disk: true, effects: 0, reports: []string{failure, failure}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			column := stub(t, canary(t, tt.kind), Recovery{DiskState: tt.disk})

			got := runOn(t, column, ConcurrentResume, shortHold())

			assert.Equal(t, []history.Type{
				start, armed, barrier, applied, exit, released, resumed, resumed, exit, reported, exit, reported, quiesced, end,
			}, got.types)
			assert.Empty(t, got.event(t, end).Error)
			assert.ElementsMatch(t, tt.reports, reports(got))
			assert.Len(t, got.dump.Effects, tt.effects)
			assert.Equal(t, tt.effects > 1, got.verdict.Duplicate)
			assert.Equal(t, tt.effects == 0, got.verdict.Lost)
			assertNoRuntimeLeft(t)
		})
	}
}

// two processes: one that loses without a claim is the runtime's answer, none
// with a claim leaves nothing to grade
func TestRun_WhenOneOfTwoResumesMakesNoClaim_TheOtherCounts(t *testing.T) {
	const afterKill = `if [ -e /tmp/started ]; then echo report=success; exit 0; fi
touch /tmp/started
`
	got := runOn(t, probeColumn(t, afterKill+writeOnce+`exit 3`), ConcurrentResume, shortHold())

	assert.Empty(t, got.event(t, end).Error)
	assert.Equal(t, []string{success}, reports(got))
	// the killed write never committed, the new process wrote once
	assert.Len(t, got.dump.Effects, 1)

	got = runOn(t, probeColumn(t, `if [ -e /tmp/started ]; then exit 4; fi
touch /tmp/started
`+writeOnce+`exit 3`), ConcurrentResume, shortHold())

	assert.Contains(t, got.event(t, end).Error, "runtime made no claim")
	assert.True(t, got.verdict.Invalid)
}

// a run the operator cut short is told from one the runtime failed, so that the
// runner can make it again
func TestRun_WhenTheHarnessIsStopped_SaysInterrupted(t *testing.T) {
	s := testStack(t)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	h := &Harness{Docker: s.docker, Root: root, Results: t.TempDir(), Tag: "t", Options: testOptions()}
	p, err := h.prepare(Spec{Column: interrupting{cancel: cancel}, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(h.Results, h.Tag), 0o755))

	require.NoError(t, h.runOne(ctx, s, p, 0))

	got := read(t, p.dir(0))
	assert.Regexp(t, "^"+InterruptedRun+": ", got.event(t, end).Error)
}

// failing cancels the harness and then fails on its own
type failing struct{ interrupting }

func (f failing) Start(context.Context, Slot, RunSpec) (Runtime, error) { return f, nil }

func (f failing) Wait(context.Context) (string, error) {
	f.cancel()
	return "", errors.New("own failure")
}

// only a run that failed of the stop is made again: this one is INVALID
func TestRun_WhenItFailsOnItsOwnWhileTheHarnessIsStopped_IsNotInterrupted(t *testing.T) {
	s := testStack(t)
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	h := &Harness{Docker: s.docker, Root: root, Results: t.TempDir(), Tag: "t", Options: testOptions()}
	p, err := h.prepare(Spec{Column: failing{interrupting{cancel: cancel}}, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(h.Results, h.Tag), 0o755))

	require.NoError(t, h.runOne(ctx, s, p, 0))

	assert.Equal(t, "own failure", read(t, p.dir(0)).event(t, end).Error)
}

// the runner records a run when its directory is there, not before
func TestHarness_WhenARunStarts_TellsOfItsDirectory(t *testing.T) {
	testStack(t) // the images
	var told []string
	h := &Harness{Docker: NewDocker(), Root: root, Results: t.TempDir(), Tag: "told", Options: testOptions()}
	h.OnRun = func(name string) error {
		assert.DirExists(t, filepath.Join(h.Results, h.Tag, name))
		told = append(told, name)
		return nil
	}
	spec := Spec{
		Column: Canary(h.Docker, canaries.GiveUp, testOptions().ClientTimeout),
		Fault:  "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1, Only: []int{1},
	}

	require.NoError(t, h.Run(testContext(t), spec))

	assert.Equal(t, []string{"canary-give-up-none-charge-direct-002"}, told)

	h.Tag = "refused"
	h.OnRun = func(string) error { return errors.New("manifest full") }
	require.ErrorContains(t, h.Run(testContext(t), spec), "manifest full")
}

// the runner fills a cell that a stop left short, without touching its runs
func TestHarness_WhenGivenIndices_MakesThoseRunsOnly(t *testing.T) {
	testStack(t) // the images
	h := &Harness{Docker: NewDocker(), Root: root, Results: t.TempDir(), Tag: "idx", Options: testOptions()}
	spec := Spec{
		Column: Canary(h.Docker, canaries.GiveUp, testOptions().ClientTimeout),
		Fault:  "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1, Only: []int{2},
	}

	require.NoError(t, h.Run(testContext(t), spec))

	entries, err := os.ReadDir(filepath.Join(h.Results, "idx"))
	require.NoError(t, err)
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	assert.Equal(t, []string{"canary-give-up-none-charge-direct-003"}, dirs)
}

func assertNoRuntimeLeft(t *testing.T) {
	t.Helper()
	left, err := testStack(t).docker.containers(testContext(t), testStack(t).Project, "runtime")
	require.NoError(t, err)
	assert.Empty(t, left)
}

func assertProxyEnabled(t *testing.T, s *Stack, name string) {
	t.Helper()
	var proxies map[string]struct {
		Enabled bool `json:"enabled"`
	}
	require.NoError(t, call(testContext(t), s.control, "GET", s.toxi.Base+"/proxies", nil, &proxies))
	assert.True(t, proxies[name].Enabled)
}
