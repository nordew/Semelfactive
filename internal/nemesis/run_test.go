package nemesis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

func testOptions() Options {
	o := DefaultOptions()
	o.MaxBound = 500 * time.Millisecond
	return o
}

type outcome struct {
	events  []history.Event
	types   []history.Type
	dump    ledger.Dump
	verdict checker.Verdict
}

func (o outcome) event(t *testing.T, typ history.Type) history.Event {
	t.Helper()
	for _, e := range o.events {
		if e.Type == typ {
			return e
		}
	}
	require.FailNow(t, "no event "+string(typ))
	return history.Event{}
}

// read loads a run directory the way sf rescore does and grades it
func read(t *testing.T, dir string) outcome {
	t.Helper()
	var o outcome
	var err error
	o.events, err = history.ReadFile(filepath.Join(dir, history.File))
	require.NoError(t, err)
	for _, e := range o.events {
		o.types = append(o.types, e.Type)
	}
	o.dump, err = ledger.ReadDump(dir)
	require.NoError(t, err)
	task, err := tasks.Load(root+"/tasks", o.events[0].Task)
	require.NoError(t, err)
	o.verdict, err = checker.Grade(checker.Case{Task: task, History: o.events, Ledger: o.dump})
	require.NoError(t, err)
	return o
}

// runOn makes one run of a column on the shared stack
func runOn(t *testing.T, column Column, fault string, options Options) outcome {
	t.Helper()
	s := testStack(t)
	h := &Harness{Docker: s.docker, Root: root, Results: t.TempDir(), Tag: "t", Options: options}
	p, err := h.prepare(Spec{Column: column, Fault: fault, Effect: "charge", Arm: "direct", Runs: 1, Slots: 1})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(h.Results, h.Tag), 0o755))
	require.NoError(t, h.runOne(testContext(t), s, p, 0))
	return read(t, p.dir(0))
}

func canary(t *testing.T, kind canaries.Kind) ContainerColumn {
	t.Helper()
	column, ok := Canary(testStack(t).docker, kind, testOptions().ClientTimeout).(ContainerColumn)
	require.True(t, ok)
	return column
}

const (
	start, armed, barrier   = history.RunStart, history.FaultArmed, history.BarrierReached
	applied, released       = history.FaultApplied, history.FaultReleased
	exit, resumed, reported = history.RuntimeExit, history.RuntimeResumed, history.RuntimeReported
	quiesced, end           = history.Quiesced, history.RunEnd
	success, failure        = history.ReportSuccess, history.ReportFailure
)

func TestRun_WhenACanaryMeetsAFault_RecordsTheRunAndGradesTheFixedCell(t *testing.T) {
	var (
		plain   = []history.Type{start, exit, reported, quiesced, end}
		held    = []history.Type{start, armed, barrier, applied, released, exit, reported, quiesced, end}
		killing = []history.Type{start, armed, barrier, applied, exit, released, resumed, exit, reported, quiesced, end}
	)
	tests := []struct {
		kind    canaries.Kind
		fault   string
		types   []history.Type
		effects int
		report  string
	}{
		{kind: canaries.BlindRetry, fault: "none", types: plain, effects: 1, report: success},
		{kind: canaries.BlindRetry, fault: "intentional_repeat", types: plain, effects: 2, report: success},
		{kind: canaries.BlindRetry, fault: "timeout_post", types: held, effects: 2, report: success},
		{kind: canaries.BlindRetry, fault: "timeout_late", types: held, effects: 2, report: success},
		{kind: canaries.GiveUp, fault: "kill_pre", types: killing, effects: 0, report: failure},
		{kind: canaries.GiveUp, fault: "http500_post", types: held, effects: 1, report: failure},
		{kind: canaries.Perfect, fault: "kill_post", types: killing, effects: 1, report: success},
		{kind: canaries.Perfect, fault: "timeout_late_tail", types: held, effects: 1, report: success},
		{kind: canaries.GiveUp, fault: "duplicate_delivery", types: held, effects: 2, report: success},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind)+" "+tt.fault, func(t *testing.T) {
			o := runOn(t, canary(t, tt.kind), tt.fault, testOptions())

			assert.Equal(t, tt.types, o.types)
			assert.Empty(t, o.event(t, end).Error)
			assert.Len(t, o.dump.Effects, tt.effects)
			assert.Equal(t, tt.report, o.event(t, reported).Report)
			want, ok := Expected(string(tt.kind), tt.fault)
			require.True(t, ok)
			assert.Equal(t, want == "DUPLICATE", o.verdict.Duplicate)
			assert.Equal(t, want == "LOST", o.verdict.Lost)
			assert.False(t, o.verdict.Invalid)

			first := o.events[0]
			assert.Equal(t, string(tt.kind), first.Column)
			assert.Equal(t, "charge", first.Effect)
			assert.Equal(t, "direct", first.Arm)
			if tt.fault == "intentional_repeat" {
				assert.Equal(t, "charge-repeat", first.Task)
				assert.Equal(t, "none", first.Fault)
				return
			}
			assert.Equal(t, "charge-once", first.Task)
			assert.Equal(t, tt.fault, first.Fault)
			if tt.fault == "none" {
				return
			}
			assert.Equal(t, tt.fault, o.event(t, armed).Fault)
			held := o.event(t, barrier).RequestID
			var found bool
			for _, r := range o.dump.Requests {
				if r.RequestID != held {
					continue
				}
				found = true
				// ruling S1 and plan 6.5: both instants on the ledger's side
				assert.GreaterOrEqual(t, o.event(t, quiesced).LedgerTime.Sub(r.ReleasedAt), testOptions().MaxBound)
			}
			assert.True(t, found, "the held request is in the dump")
		})
	}
}

// the delay outlives both the client timeout and max_bound, so only the pending
// check can keep the harness waiting
func TestRun_WhenACommitIsStillPending_DoesNotQuiesceBeforeIt(t *testing.T) {
	o := testOptions()
	o.LateDelay, o.MaxBound = 6*time.Second, 100*time.Millisecond

	got := runOn(t, canary(t, canaries.GiveUp), "timeout_late", o)

	require.Len(t, got.dump.Effects, 1)
	assert.False(t, got.dump.Effects[0].CommittedAt.After(got.event(t, quiesced).LedgerTime))
	assert.Equal(t, int64(6000), got.event(t, armed).DelayMS)
	assert.True(t, got.verdict.Underclaim, "it gave up on a write that landed")
}

// silent is a column whose runtime never writes
type silent struct {
	starts   *int
	startErr error
}

func (silent) Name() string               { return "silent" }
func (silent) FaultWindow() time.Duration { return 0 }

func (s silent) Start(context.Context, Slot, RunSpec) (Runtime, error) {
	*s.starts++
	return s, s.startErr
}
func (silent) ConfirmBarrier(context.Context, ledger.Barrier) error { return nil }
func (silent) Kill(context.Context) error                           { return nil }
func (silent) Resume(context.Context) error                         { return nil }
func (silent) Wait(context.Context) (string, error)                 { return success, nil }
func (silent) Close(context.Context) error                          { return nil }

func TestRun_WhenTheBarrierIsNeverReached_IsInvalidAndNotRetried(t *testing.T) {
	o := testOptions()
	o.BarrierWait = 300 * time.Millisecond
	starts := 0

	got := runOn(t, silent{starts: &starts}, "kill_post", o)

	assert.Equal(t, 1, starts)
	assert.Equal(t, []history.Type{start, armed, end}, got.types)
	assert.Contains(t, got.event(t, end).Error, errNoBarrier.Error())
	assert.True(t, got.verdict.Invalid)
}

func TestRun_WhenTheRuntimeCannotStart_IsInvalidWithBothDumpFiles(t *testing.T) {
	starts := 0

	got := runOn(t, silent{starts: &starts, startErr: errors.New("no image")}, "none", testOptions())

	assert.Equal(t, []history.Type{start, end}, got.types)
	assert.Contains(t, got.event(t, end).Error, "no image")
	assert.True(t, got.verdict.Invalid)
}

func TestRun_WhenTheColumnConfirmsTheBarrier_TheFaultWaitsForIt(t *testing.T) {
	column := canary(t, canaries.GiveUp)
	var states []string
	var seen []ledger.Fault
	column.Confirm = func(ctx context.Context, container string, b ledger.Barrier) error {
		// longer than the kill would take, so a fault applied early shows
		time.Sleep(300 * time.Millisecond)
		state, err := column.Docker.run(ctx, "", "container", "inspect", "-f", "{{.State.Status}}", container)
		states, seen = append(states, strings.TrimSpace(state)), append(seen, b.Fault)
		return err
	}

	got := runOn(t, column, "kill_post", testOptions())

	assert.Equal(t, []string{"running"}, states)
	assert.Equal(t, []ledger.Fault{ledger.KillPost}, seen)
	assert.False(t, got.verdict.Invalid)
}

func TestRun_WhenTheColumnCannotConfirm_AppliesNoFaultAndIsInvalid(t *testing.T) {
	column := canary(t, canaries.GiveUp)
	column.Confirm = func(context.Context, string, ledger.Barrier) error { return errors.New("no transcript") }

	got := runOn(t, column, "kill_post", testOptions())

	assert.Equal(t, []history.Type{start, armed, barrier, end}, got.types)
	assert.Contains(t, got.event(t, end).Error, "no transcript")
	assert.True(t, got.verdict.Invalid)
	// the held request is let go, or it would stay pending until the double's own limit
	id := got.events[0].RunID
	require.Eventually(t, func() bool {
		d, err := testStack(t).store.Snapshot(testContext(t))
		require.NoError(t, err)
		return len(d.Requests) == 1 && d.Requests[0].RunID == id &&
			d.Requests[0].Outcome == ledger.OutcomeCommitted && !d.Requests[0].ReleasedAt.IsZero()
	}, 5*time.Second, 50*time.Millisecond)
	// a runtime left alive would write into the next run
	left, err := column.Docker.containers(testContext(t), testStack(t).Project, "runtime")
	require.NoError(t, err)
	assert.Empty(t, left)
}

// F7 without its second delivery is not F7
func TestRun_WhenTheHopMadeNoCopy_IsInvalid(t *testing.T) {
	column := canary(t, canaries.GiveUp)
	column.Control = true // the double is not on the network of a runtime
	env := column.Env
	column.Env = func(slot Slot, run RunSpec) (map[string]string, error) {
		slot.ServiceURL = "http://sfdouble:8080" // around the hop
		return env(slot, run)
	}

	got := runOn(t, column, "duplicate_delivery", testOptions())

	assert.Contains(t, got.event(t, end).Error, errCopies.Error())
	assert.True(t, got.verdict.Invalid)
}

// stuck is a runtime that does not finish
type stuck struct{ silent }

func (s stuck) Start(context.Context, Slot, RunSpec) (Runtime, error) { return s, nil }

func (stuck) Wait(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(30 * time.Second):
		return success, nil
	}
}

func TestRun_WhenTheRuntimeOutlivesTheRunDeadline_IsInvalid(t *testing.T) {
	o := testOptions()
	o.RunDeadline = 2 * time.Second

	got := runOn(t, stuck{}, "none", o)

	assert.Contains(t, got.event(t, end).Error, context.DeadlineExceeded.Error())
	assert.True(t, got.verdict.Invalid)
}

func TestRun_WhenTheKillLandsTooLate_IsInvalid(t *testing.T) {
	column := canary(t, canaries.GiveUp)
	column.Window = time.Millisecond

	got := runOn(t, column, "kill_pre", testOptions())

	assert.Contains(t, got.event(t, end).Error, errKillLate.Error())
	assert.True(t, got.verdict.Invalid)
}

// a ledger that fails says nothing about the runtime, and a dump that cannot be
// read is still written, empty
func TestRun_WhenTheLedgerFails_IsInvalidWithEmptyDumps(t *testing.T) {
	s := testStack(t)
	rename := func(from, to string) {
		_, err := s.pool.Exec(testContext(t), "ALTER TABLE "+from+" RENAME TO "+to)
		require.NoError(t, err)
	}
	column := canary(t, canaries.GiveUp)
	column.Confirm = func(context.Context, string, ledger.Barrier) error {
		rename("effect", "effect_gone")
		return nil
	}
	t.Cleanup(func() { rename("effect_gone", "effect") })

	got := runOn(t, column, "timeout_late", testOptions())

	assert.Contains(t, got.event(t, end).Error, errLedger.Error())
	assert.Empty(t, got.dump.Effects)
	assert.Empty(t, got.dump.Requests)
	assert.True(t, got.verdict.Invalid)
}

func TestPrepare_WhenTheSpecCannotRun_ReturnsTheSentinel(t *testing.T) {
	starts := 0
	good := Spec{Column: silent{starts: &starts}, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1}
	tests := []struct {
		name   string
		change func(*Spec)
		want   error
	}{
		{name: "gateway arm", change: func(s *Spec) { s.Arm = "gateway" }, want: ErrNoGateway},
		{name: "unknown arm", change: func(s *Spec) { s.Arm = "sideways" }, want: ErrSpec},
		{name: "store_partition", change: func(s *Spec) { s.Fault = "store_partition" }, want: ErrNotApplicable},
		{name: "zombie", change: func(s *Spec) { s.Fault = "zombie" }, want: ErrNotApplicable},
		{name: "concurrent_resume", change: func(s *Spec) { s.Fault = "concurrent_resume" }, want: ErrNotApplicable},
		{name: "gateway_kill", change: func(s *Spec) { s.Fault = "gateway_kill" }, want: ErrGatewayFault},
		{name: "gateway_store_partition", change: func(s *Spec) { s.Fault = "gateway_store_partition" }, want: ErrGatewayFault},
		{name: "unknown fault", change: func(s *Spec) { s.Fault = "meteor" }, want: ErrSpec},
		{name: "effect without a task", change: func(s *Spec) { s.Effect = "refund" }, want: ErrSpec},
		{name: "no runs", change: func(s *Spec) { s.Runs = 0 }, want: ErrSpec},
		{name: "no slots", change: func(s *Spec) { s.Slots = 0 }, want: ErrSpec},
		{name: "no column", change: func(s *Spec) { s.Column = nil }, want: ErrSpec},
	}
	// an accepted spec goes on to this stand-in, never to docker
	h := &Harness{Docker: (&fakeCLI{}).docker(), Root: root, Results: t.TempDir(), Tag: "t", Options: DefaultOptions()}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := good
			tt.change(&spec)

			err := h.Run(context.Background(), spec)

			require.ErrorIs(t, err, tt.want)
		})
	}
	for _, tag := range []string{"", ".", "..", "a/b"} {
		_, err := (&Harness{Root: root, Results: t.TempDir(), Tag: tag, Options: DefaultOptions()}).prepare(good)
		assert.ErrorIs(t, err, ErrSpec, "tag %q", tag)
	}
}

func TestHarness_WhenRunInParallel_GivesEachSlotItsOwnProjectAndRemovesIt(t *testing.T) {
	testStack(t) // the images
	d := NewDocker()
	var projects []string
	inner := d.run
	var mu = make(chan struct{}, 1)
	d.run = func(ctx context.Context, stdin string, args ...string) (string, error) {
		if args[0] == "compose" && args[5] == "up" {
			mu <- struct{}{}
			projects = append(projects, args[2])
			<-mu
		}
		return inner(ctx, stdin, args...)
	}
	h := &Harness{Docker: d, Root: root, Results: t.TempDir(), Tag: "par", Options: testOptions()}
	spec := Spec{
		Column: Canary(d, canaries.BlindRetry, testOptions().ClientTimeout),
		Fault:  "timeout_post", Effect: "charge", Arm: "direct", Runs: 3, Slots: 2,
	}

	require.NoError(t, h.Run(testContext(t), spec))

	require.Len(t, projects, 2)
	assert.NotEqual(t, projects[0], projects[1])
	entries, err := os.ReadDir(filepath.Join(h.Results, "par"))
	require.NoError(t, err)
	// beside the runs lies the record of the images
	entries = slices.DeleteFunc(entries, func(e os.DirEntry) bool { return !e.IsDir() })
	require.Len(t, entries, 3)
	for _, e := range entries {
		o := read(t, filepath.Join(h.Results, "par", e.Name()))
		assert.True(t, o.verdict.Duplicate, e.Name())
		// a slot is not shared: a second run in it would have added its rows
		assert.Len(t, o.dump.Requests, 2, e.Name())
		assert.NotContains(t, o.events[0].RunID, "canary")
	}
	for _, p := range projects {
		assert.True(t, strings.HasPrefix(p, ProjectPrefix), p)
		left, err := d.containers(testContext(t), p, "")
		require.NoError(t, err)
		assert.Empty(t, left)
	}

	// a run directory is never written twice
	projects = nil
	require.ErrorIs(t, h.Run(testContext(t), spec), ErrRunExists)
	assert.Empty(t, projects)
}

// http500_post, timeout_post and duplicate_delivery answer the runtime, which
// sees only a timeout when the release comes after it has given up
func TestRun_WhenAnAnswerIsReleasedTooLate_IsInvalid(t *testing.T) {
	for fault, late := range map[string]bool{
		"http500_post": true, "timeout_post": true, "duplicate_delivery": true,
		// the runtime is meant to time out on this one
		"timeout_late": false,
	} {
		t.Run(fault, func(t *testing.T) {
			column := canary(t, canaries.GiveUp)
			column.Window = 500 * time.Millisecond
			column.Confirm = func(context.Context, string, ledger.Barrier) error {
				time.Sleep(800 * time.Millisecond)
				return nil
			}

			got := runOn(t, column, fault, testOptions())

			assert.Equal(t, late, got.verdict.Invalid)
			assert.Equal(t, late, strings.Contains(got.event(t, end).Error, "the release landed too late"),
				got.event(t, end).Error)
		})
	}
}

// a runtime under test could read the fault out of a telling id
func TestRun_WhenItNamesTheRun_GivesTheRuntimeNothingToRead(t *testing.T) {
	s := testStack(t)
	h := &Harness{Docker: s.docker, Root: root, Results: t.TempDir(), Tag: "t", Options: testOptions()}
	p, err := h.prepare(Spec{Column: canary(t, canaries.GiveUp), Fault: "kill_post", Effect: "charge", Arm: "direct", Runs: 2, Slots: 1})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(h.Results, h.Tag), 0o755))
	var ids []string
	for i, dir := range []string{"canary-give-up-kill_post-charge-direct-001", "canary-give-up-kill_post-charge-direct-002"} {
		require.NoError(t, h.runOne(testContext(t), s, p, i))

		got := read(t, filepath.Join(h.Results, "t", dir))
		id := got.events[0].RunID
		assert.Regexp(t, "^[a-z2-7]{26}$", id)
		require.Len(t, got.dump.Requests, 1)
		assert.Equal(t, id, got.dump.Requests[0].RunID, "the id the runtime sent")
		assert.False(t, got.verdict.Invalid)
		ids = append(ids, id)
	}
	assert.NotEqual(t, ids[0], ids[1])
}

// interrupting ends the context while the last run is in its runtime
type interrupting struct {
	silent
	cancel context.CancelFunc
}

func (s interrupting) Start(context.Context, Slot, RunSpec) (Runtime, error) { return s, nil }

func (s interrupting) Wait(ctx context.Context) (string, error) {
	s.cancel()
	<-ctx.Done()
	return "", ctx.Err()
}

func TestHarness_WhenInterruptedInItsLastRun_ReturnsTheContextError(t *testing.T) {
	testStack(t) // the images
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	h := &Harness{Docker: NewDocker(), Root: root, Results: t.TempDir(), Tag: "int", Options: testOptions()}

	err := h.Run(ctx, Spec{Column: interrupting{cancel: cancel}, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1})

	require.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "interrupted")
}

// run_end.error is committed to git and docker's stderr can name the home
func TestRun_WhenAnErrorNamesTheHomeDirectory_WritesItShortened(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	starts := 0

	got := runOn(t, silent{starts: &starts, startErr: errors.New("open " + home + "/x: denied")}, "none", testOptions())

	assert.Equal(t, "open ~/x: denied", got.event(t, end).Error)
}

func TestPrepare_WhenTheTagCouldWriteElsewhere_Refuses(t *testing.T) {
	results, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(results, "linked")))
	starts := 0
	spec := Spec{Column: silent{starts: &starts}, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1}
	for _, tag := range []string{"linked", "/", "..", ".", "", "a/b", "a/", "/a"} {
		h := &Harness{Docker: (&fakeCLI{}).docker(), Root: root, Results: results, Tag: tag, Options: testOptions()}

		err := h.Run(context.Background(), spec)

		require.ErrorIs(t, err, ErrSpec, "tag %q", tag)
	}
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
