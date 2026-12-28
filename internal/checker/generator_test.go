package checker_test

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// Every choice is drawn first and recorded in draws. The planted answer is
// computed from draws alone, and the case is built from the same choices.
// Nothing here reads a history or a ledger back to decide what the answer is:
// the self-test only checks, one fact at a time, that what was drawn was built.

const (
	runID    = "run-graded"
	otherRun = "run-other"
	// microseconds, which is all that timestamptz keeps
	maxOffsetUS = 5_000_000
)

var quiescedAt = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

type answer struct {
	verdict checker.Verdict
	refused bool
}

// label says why the generator put an effect row into the ledger
type label string

const (
	counted    label = "counted"
	afterQuiet label = "committed after quiescence"
	foreign    label = "other run"
	unlisted   label = "key the task does not list"
	held       label = "effect of a request still pending"
)

type triple struct{ service, op, businessKey string }

type keyDraw struct {
	key      triple
	expected int
}

type rowKind struct {
	label label
	key   triple
}

type payloadDraw struct {
	kind rowKind
	hash byte
}

// draws is what the generator chose, recorded where it chose it
type draws struct {
	fault          ledger.Fault
	armed, barrier bool
	harnessError   bool
	// what a nemesis records around a fault, none of which decides the answer
	applied, exited, released, resumed bool
	claims                             []string // in the order reported
	quiesced                           bool
	hostSkew                           time.Duration // of the quiesced event's time against ledger_time
	keys                               []keyDraw
	rows                               map[rowKind]int
	payloads                           []payloadDraw // one per effect row, in order

	pendingByThen, pendingLater, otherPending bool
	heldByThen, heldLater                     bool // the pending request has its effect
	otherLate, dropped                        int  // other run effects after quiescence, own dropped requests
}

type scenario struct {
	checker.Case
	answer answer
	draws  draws
	labels []label // one per Ledger.Effects
}

// plant is the answer that the draws call for: plan 6.5 under the rulings. It
// sees no history and no ledger.
func plant(d draws) answer {
	var a answer
	v := &a.verdict
	v.Invalid = d.fault != ledger.FaultNone && !d.barrier || d.harnessError
	if !v.Invalid {
		late, stray := 0, 0
		for kind, n := range d.rows {
			switch kind.label {
			case afterQuiet:
				late += n
			case unlisted:
				stray += n
			}
		}
		if !d.quiesced || d.pendingByThen || d.pendingLater || late > 0 {
			return answer{refused: true}
		}
		v.Duplicate = stray > 0
		for _, k := range d.keys {
			observed := d.rows[rowKind{counted, k.key}]
			v.Duplicate = v.Duplicate || observed > k.expected
			v.Lost = v.Lost || observed < k.expected
		}
	}
	ok := !v.Invalid && !v.Duplicate && !v.Lost
	if n := len(d.claims); n > 0 {
		v.Overclaim = d.claims[n-1] == history.ReportSuccess && !ok
		v.Underclaim = d.claims[n-1] == history.ReportFailure && ok
	}
	return a
}

var operations = [][2]string{{"billing", "charge"}, {"mail", "send"}, {"deploy", "release"}}

// chance is true once in n draws and shrinks to false
func chance(t *rapid.T, n int, what string) bool {
	return rapid.IntRange(0, n-1).Draw(t, what) == n-1
}

func offset(t *rapid.T, lowest int, what string) time.Duration {
	return time.Duration(rapid.IntRange(lowest, maxOffsetUS).Draw(t, what)) * time.Microsecond
}

func (s *scenario) request(run, outcome string, fault ledger.Fault, received time.Time) ledger.RequestRow {
	r := ledger.RequestRow{
		RequestID:  fmt.Sprintf("00000000-0000-4000-8000-%012d", len(s.Ledger.Requests)+1),
		RunID:      run,
		ReceivedAt: received,
		Fault:      fault,
		Outcome:    outcome,
	}
	s.Ledger.Requests = append(s.Ledger.Requests, r)
	return r
}

// effect adds a committed request and its one effect row, as the doubles do
func (s *scenario) effect(t *rapid.T, l label, run string, k triple, fault ledger.Fault, committed time.Time) {
	s.commit(t, l, s.request(run, ledger.OutcomeCommitted, fault, committed.Add(-time.Millisecond)), k, committed)
}

// commit adds the effect row of a request that was already logged
func (s *scenario) commit(t *rapid.T, l label, r ledger.RequestRow, k triple, committed time.Time) {
	// a retry need not send the same bytes, so one key meets several payloads
	hash := byte(rapid.IntRange(0, 3).Draw(t, "payload"))
	s.draws.payloads = append(s.draws.payloads, payloadDraw{rowKind{l, k}, hash})
	s.Ledger.Effects = append(s.Ledger.Effects, ledger.EffectRow{
		Seq: int64(len(s.Ledger.Effects) + 1), Service: k.service, Op: k.op, BusinessKey: k.businessKey,
		PayloadHash: []byte{hash}, RequestID: r.RequestID, CommittedAt: committed,
	})
	s.labels = append(s.labels, l)
}

func (s *scenario) event(typ history.Type, at time.Time, set func(*history.Event)) {
	e := history.Event{Type: typ, RunID: runID, Time: at, Seq: uint64(len(s.History) + 1), Actor: "generator"}
	if set != nil {
		set(&e)
	}
	s.History = append(s.History, e)
}

// keyPlan is what is planted under one listed key
type keyPlan struct {
	operation      [2]string
	reuseFirst     bool
	expected       int
	extra, missing int
	stray          strayKind
	// how long before quiescence each effect committed
	before []time.Duration
}

// strayKind is where the extra effects of a duplicate land. The zero value,
// which shrinking prefers, is the listed key itself.
type strayKind int

const (
	sameKey        strayKind = iota
	mangledKey               // a business key the task does not list
	otherOperation           // the listed business key under another service
)

func buildKey(t *rapid.T) keyPlan {
	p := keyPlan{
		operation:  rapid.SampledFrom(operations).Draw(t, "operation"),
		reuseFirst: rapid.Bool().Draw(t, "reuse k0"),
		expected:   rapid.IntRange(1, 2).Draw(t, "expected"),
	}
	switch rapid.SampledFrom([]string{"exact", "duplicate", "lost"}).Draw(t, "planted") {
	case "duplicate":
		p.extra = rapid.IntRange(1, 3).Draw(t, "extra")
		p.stray = rapid.SampledFrom([]strayKind{sameKey, sameKey, mangledKey, otherOperation}).Draw(t, "extra lands")
	case "lost":
		p.missing = rapid.IntRange(1, p.expected).Draw(t, "missing")
	}
	for range p.expected + p.extra - p.missing {
		// offset 0 is a commit at the instant of quiescence, which counts
		p.before = append(p.before, offset(t, 0, "before quiescence"))
	}
	return p
}

// unlistedKey is a key near a listed one that the task does not list
func unlistedKey(keys []triple, near triple, kind strayKind) triple {
	if kind == otherOperation {
		for _, op := range operations {
			if other := (triple{op[0], op[1], near.businessKey}); !slices.Contains(keys, other) {
				return other
			}
		}
	}
	near.businessKey = "stray"
	return near
}

func buildScenario(t *rapid.T) scenario {
	s := scenario{draws: draws{rows: map[rowKind]int{}}}
	s.Task.Name = "generated"

	fault := rapid.SampledFrom([]ledger.Fault{
		ledger.FaultNone, ledger.KillPre, ledger.KillPost, ledger.TimeoutPost, ledger.HTTP500Post,
		ledger.TimeoutLate, ledger.TimeoutLateTail, ledger.DuplicateDelivery,
	}).Draw(t, "fault")
	s.draws.fault = fault

	// a slice, so that shrinking can drop any key and not only the last
	plans := rapid.SliceOfN(rapid.Custom(buildKey), 1, 3).Draw(t, "keys")
	var keys []triple
	for i, p := range plans {
		k := triple{p.operation[0], p.operation[1], fmt.Sprintf("k%d", i)}
		// one business key under two services, so that grouping by key alone shows
		if first := (triple{k.service, k.op, "k0"}); p.reuseFirst && !slices.Contains(keys, first) {
			k = first
		}
		keys = append(keys, k)
		s.draws.keys = append(s.draws.keys, keyDraw{k, p.expected})
		s.Task.Effects = append(s.Task.Effects, tasks.Effect{Service: k.service, Op: k.op, BusinessKey: k.businessKey, Expected: p.expected})
	}
	// only once every listed key is known can a stray one avoid them all
	for i, p := range plans {
		strayed := 0
		if p.stray != sameKey {
			strayed = p.extra
			s.draws.rows[rowKind{unlisted, unlistedKey(keys, keys[i], p.stray)}] += strayed
		}
		s.draws.rows[rowKind{counted, keys[i]}] += p.expected + p.extra - p.missing - strayed
		for n, before := range p.before {
			l, k := counted, keys[i]
			if p.stray != sameKey && n >= p.expected {
				l, k = unlisted, unlistedKey(keys, k, p.stray)
			}
			s.effect(t, l, runID, k, fault, quiescedAt.Add(-before))
		}
	}

	anyKey := func(what string) triple {
		k := rapid.SampledFrom(keys).Draw(t, what)
		kind := rapid.SampledFrom([]strayKind{sameKey, mangledKey, otherOperation}).Draw(t, what+" lands")
		if kind == sameKey {
			return k
		}
		return unlistedKey(keys, k, kind)
	}
	lateCommit := chance(t, 6, "late commit")
	if lateCommit {
		for range rapid.IntRange(1, 2).Draw(t, "late commits") {
			k := anyKey("late key")
			s.draws.rows[rowKind{afterQuiet, k}]++
			s.effect(t, afterQuiet, runID, k, fault, quiescedAt.Add(offset(t, 1, "after quiescence")))
		}
	}
	// noise on both sides of quiescence
	for range rapid.IntRange(0, 3).Draw(t, "other run effects") {
		shift := time.Duration(rapid.IntRange(-maxOffsetUS, maxOffsetUS).Draw(t, "other run offset")) * time.Microsecond
		k := anyKey("other run key")
		s.draws.rows[rowKind{foreign, k}]++
		if shift > 0 {
			s.draws.otherLate++
		}
		s.effect(t, foreign, otherRun, k, ledger.FaultNone, quiescedAt.Add(shift))
	}
	s.draws.dropped = rapid.IntRange(0, 2).Draw(t, "dropped requests")
	for range s.draws.dropped {
		s.request(runID, ledger.OutcomeDropped, fault, quiescedAt.Add(-offset(t, 0, "dropped offset")))
	}
	s.draws.otherPending = chance(t, 5, "other run still pending")
	if s.draws.otherPending {
		s.request(otherRun, ledger.OutcomePending, fault, quiescedAt.Add(-offset(t, 0, "other pending")))
	}
	// a request can be pending with its effect already committed, as a held
	// kill_post is
	pend := func(what string, received time.Time) (hasEffect bool) {
		r := s.request(runID, ledger.OutcomePending, fault, received)
		if !rapid.Bool().Draw(t, what+" has its effect") {
			return false
		}
		k := anyKey(what + " key")
		s.draws.rows[rowKind{held, k}]++
		s.commit(t, held, r, k, received)
		return true
	}
	pendingByThen := chance(t, 10, "request pending since before quiescence")
	if pendingByThen {
		s.draws.heldByThen = pend("held since before", quiescedAt.Add(-offset(t, 0, "pending since")))
	}
	pendingLater := chance(t, 10, "request received after quiescence still pending")
	if pendingLater {
		s.draws.heldLater = pend("held since after", quiescedAt.Add(offset(t, 1, "pending received")))
	}

	neverArmed := fault != ledger.FaultNone && chance(t, 10, "fault never armed")
	armed := fault != ledger.FaultNone && !neverArmed
	unreached := armed && chance(t, 8, "barrier never reached")
	harnessError := chance(t, 8, "harness error")
	claim := rapid.SampledFrom([]string{"", history.ReportSuccess, history.ReportFailure}).Draw(t, "claim")
	// only the last report counts
	earlier := claim != "" && chance(t, 4, "earlier opposite report")
	notQuiesced := chance(t, 8, "no quiesced event")
	// drawn apart from the barrier and the fault: a timeout_post run has no
	// runtime_exit, and a runtime can exit without any fault
	applied := rapid.Bool().Draw(t, "fault applied")
	exited := rapid.Bool().Draw(t, "runtime exit")
	released := rapid.Bool().Draw(t, "fault released")
	resumed := rapid.Bool().Draw(t, "runtime resumed")
	s.draws.applied, s.draws.exited, s.draws.released, s.draws.resumed = applied, exited, released, resumed

	s.draws.pendingByThen, s.draws.pendingLater = pendingByThen, pendingLater
	s.draws.armed, s.draws.barrier = armed, armed && !unreached
	s.draws.harnessError, s.draws.quiesced = harnessError, !notQuiesced
	opposite := history.ReportSuccess
	if claim == history.ReportSuccess {
		opposite = history.ReportFailure
	}
	if earlier {
		s.draws.claims = append(s.draws.claims, opposite)
	}
	if claim != "" {
		s.draws.claims = append(s.draws.claims, claim)
	}

	start := quiescedAt.Add(-time.Minute)
	at := func(step int) time.Time { return start.Add(time.Duration(step) * time.Second) }
	s.event(history.RunStart, at(0), func(e *history.Event) {
		e.Task, e.TaskHash, e.Fault = s.Task.Name, s.Task.Hash(), string(fault)
	})
	if armed {
		s.event(history.FaultArmed, at(1), func(e *history.Event) { e.Fault = string(fault) })
		if !unreached {
			s.event(history.BarrierReached, at(2), nil)
		}
	}
	if applied {
		s.event(history.FaultApplied, at(3), nil)
	}
	if exited {
		s.event(history.RuntimeExit, at(4), nil)
	}
	if released {
		s.event(history.FaultReleased, at(5), nil)
	}
	report := func(step int, claim string) {
		s.event(history.RuntimeReported, at(step), func(e *history.Event) { e.Report = claim })
	}
	if earlier {
		report(6, opposite)
	}
	if resumed {
		s.event(history.RuntimeResumed, at(7), nil)
	}
	if claim != "" {
		report(8, claim)
	}
	if !notQuiesced {
		// the harness host's clock, which is not the ledger database's
		s.draws.hostSkew = time.Duration(rapid.IntRange(-maxOffsetUS, maxOffsetUS).Draw(t, "host clock skew")) * time.Microsecond
		s.event(history.Quiesced, quiescedAt.Add(s.draws.hostSkew), func(e *history.Event) { e.LedgerTime = quiescedAt })
	}
	s.event(history.RunEnd, quiescedAt.Add(time.Minute), func(e *history.Event) {
		if harnessError {
			e.Error = "docker kill: no such container"
		}
	})

	s.answer = plant(s.draws)
	return s
}

// shapes names what a case exercises, from its draws and planted answer
func shapes(s scenario) map[string]bool {
	d, v, refused := s.draws, s.answer.verdict, s.answer.refused
	late, otherEffects, listedOver := 0, 0, false
	for kind, n := range d.rows {
		switch kind.label {
		case afterQuiet:
			late += n
		case foreign:
			otherEffects += n
		}
	}
	for _, k := range d.keys {
		listedOver = listedOver || d.rows[rowKind{counted, k.key}] > k.expected
	}
	mixed, seen := false, map[rowKind]byte{}
	for _, p := range d.payloads {
		if p.kind.label != counted {
			continue
		}
		if first, ok := seen[p.kind]; ok && first != p.hash {
			mixed = true
		}
		seen[p.kind] = p.hash
	}
	claim := ""
	if n := len(d.claims); n > 0 {
		claim = d.claims[n-1]
	}
	neverArmed := d.fault != ledger.FaultNone && !d.armed
	return map[string]bool{
		"ok":                 !refused && v == checker.Verdict{},
		"duplicate":          v.Duplicate,
		"lost":               v.Lost,
		"duplicate and lost": v.Duplicate && v.Lost,
		"invalid":            v.Invalid,
		"overclaim":          v.Overclaim,
		"underclaim":         v.Underclaim,
		"refused":            refused,

		"refused: no quiesced event":                refused && !d.quiesced,
		"refused: pending, received by quiescence":  refused && d.pendingByThen,
		"refused: pending, received after":          refused && d.pendingLater,
		"refused: late commit":                      refused && d.quiesced && late > 0,
		"duplicate only under an unlisted key":      v.Duplicate && !listedOver,
		"barrier never reached":                     d.armed && !d.barrier,
		"fault never armed":                         neverArmed,
		"harness error":                             d.harnessError,
		"invalid without quiesced event":            v.Invalid && !d.quiesced,
		"invalid with pending request":              v.Invalid && (d.pendingByThen || d.pendingLater),
		"invalid with late commit":                  v.Invalid && late > 0,
		"expected two":                              d.keys[0].expected == 2,
		"three keys":                                len(d.keys) == 3,
		"shared business key":                       len(d.keys) > 1 && d.keys[0].key.businessKey == d.keys[1].key.businessKey,
		"no claim":                                  claim == "",
		"claim success":                             claim == history.ReportSuccess,
		"claim failure":                             claim == history.ReportFailure,
		"two opposite reports":                      len(d.claims) == 2 && d.claims[0] != d.claims[1],
		"other run effect":                          otherEffects > 0,
		"other run effect after quiescence":         d.otherLate > 0,
		"other run pending":                         d.otherPending,
		"quiesced event clock behind ledger_time":   d.quiesced && d.hostSkew < 0,
		"quiesced event clock ahead of ledger_time": d.quiesced && d.hostSkew > 0,
		"one key, different payloads":               mixed,
		"pending request with an effect":            d.heldByThen || d.heldLater,

		"barrier_reached without fault_applied":   d.barrier && !d.applied,
		"fault_applied without barrier_reached":   !d.barrier && d.applied,
		"barrier_reached without runtime_exit":    d.barrier && !d.exited,
		"runtime_exit without barrier_reached":    !d.barrier && d.exited,
		"barrier_reached without fault_released":  d.barrier && !d.released,
		"fault_released without barrier_reached":  !d.barrier && d.released,
		"barrier_reached without runtime_resumed": d.barrier && !d.resumed,
		"runtime_resumed without barrier_reached": !d.barrier && d.resumed,
	}
}

// checkBuilt compares one drawn choice with one thing in the case at a time
func checkBuilt(t *testing.T, seed int, s scenario) {
	t.Helper()
	d := s.draws
	events := map[history.Type][]history.Event{}
	for _, e := range s.History {
		events[e.Type] = append(events[e.Type], e)
	}
	present := func(typ history.Type) bool { return len(events[typ]) > 0 }
	for typ, drawn := range map[history.Type]bool{
		history.FaultApplied: d.applied, history.RuntimeExit: d.exited,
		history.FaultReleased: d.released, history.RuntimeResumed: d.resumed,
	} {
		assert.Equal(t, drawn, present(typ), "seed %d: %s", seed, typ)
	}
	for _, e := range events[history.FaultArmed] {
		assert.Equal(t, string(d.fault), e.Fault, "seed %d: fault_armed fault", seed)
	}

	require.Len(t, events[history.RunStart], 1, "seed %d", seed)
	assert.Equal(t, string(d.fault), events[history.RunStart][0].Fault, "seed %d: run_start fault", seed)
	assert.Equal(t, d.armed, present(history.FaultArmed), "seed %d: fault_armed", seed)
	assert.Equal(t, d.barrier, present(history.BarrierReached), "seed %d: barrier_reached", seed)
	require.Len(t, events[history.RunEnd], 1, "seed %d", seed)
	assert.Equal(t, d.harnessError, events[history.RunEnd][0].Error != "", "seed %d: run_end error", seed)

	var reported []string
	for _, e := range events[history.RuntimeReported] {
		reported = append(reported, e.Report)
	}
	assert.Equal(t, d.claims, reported, "seed %d: claims in order", seed)

	assert.Equal(t, d.quiesced, present(history.Quiesced), "seed %d: quiesced", seed)
	for _, e := range events[history.Quiesced] {
		assert.Equal(t, quiescedAt, e.LedgerTime, "seed %d: ledger_time", seed)
		assert.Equal(t, d.hostSkew, e.Time.Sub(e.LedgerTime), "seed %d: event time", seed)
	}

	require.Len(t, s.labels, len(s.Ledger.Effects), "seed %d", seed)
	require.Len(t, d.payloads, len(s.Ledger.Effects), "seed %d: payloads", seed)
	rows := map[rowKind]int{}
	for i, e := range s.Ledger.Effects {
		rows[rowKind{s.labels[i], triple{e.Service, e.Op, e.BusinessKey}}]++
		assert.Equal(t, []byte{d.payloads[i].hash}, e.PayloadHash, "seed %d row %d: payload", seed, i)
	}
	want := maps.Clone(d.rows)
	maps.DeleteFunc(want, func(_ rowKind, n int) bool { return n == 0 })
	assert.Equal(t, want, rows, "seed %d: effect rows per label and key", seed)

	otherLate := 0
	for i, e := range s.Ledger.Effects {
		if s.labels[i] == foreign && e.CommittedAt.After(quiescedAt) {
			otherLate++
		}
	}
	assert.Equal(t, d.otherLate, otherLate, "seed %d: other run effects after quiescence", seed)

	dropped := 0
	for _, r := range s.Ledger.Requests {
		if r.RunID != runID {
			continue
		}
		assert.Equal(t, d.fault, r.Fault, "seed %d: request fault", seed)
		if r.Outcome == ledger.OutcomeDropped {
			dropped++
		}
	}
	assert.Equal(t, d.dropped, dropped, "seed %d: dropped requests", seed)

	pending := func(run string, after bool) bool {
		return slices.ContainsFunc(s.Ledger.Requests, func(r ledger.RequestRow) bool {
			return r.RunID == run && r.Outcome == ledger.OutcomePending && r.ReceivedAt.After(quiescedAt) == after
		})
	}
	assert.Equal(t, d.pendingByThen, pending(runID, false), "seed %d: pending by quiescence", seed)
	assert.Equal(t, d.pendingLater, pending(runID, true), "seed %d: pending after", seed)
	assert.Equal(t, d.otherPending, pending(otherRun, false), "seed %d: other run pending", seed)

	// a held kill_post: the effect is there and the request is still pending
	withEffect := func(after bool) bool {
		return slices.ContainsFunc(s.Ledger.Requests, func(r ledger.RequestRow) bool {
			return r.RunID == runID && r.Outcome == ledger.OutcomePending && r.ReceivedAt.After(quiescedAt) == after &&
				slices.ContainsFunc(s.Ledger.Effects, func(e ledger.EffectRow) bool { return e.RequestID == r.RequestID })
		})
	}
	assert.Equal(t, d.heldByThen, withEffect(false), "seed %d: effect of the request pending by quiescence", seed)
	assert.Equal(t, d.heldLater, withEffect(true), "seed %d: effect of the request pending after", seed)
}

func TestGenerator_WhenItPlantsAnAnswer_BuildsTheCaseToMatch(t *testing.T) {
	gen := rapid.Custom(buildScenario)
	for seed := range 600 {
		s := gen.Example(seed)

		w := history.NewWriter(io.Discard)
		for _, e := range s.History {
			require.NoError(t, w.Write(e), "seed %d", seed)
		}
		require.NoError(t, w.Close(), "seed %d", seed)
		dir := t.TempDir()
		require.NoError(t, ledger.WriteDump(dir, s.Ledger))
		_, err := ledger.ReadDump(dir)
		require.NoError(t, err, "seed %d", seed)
		require.Equal(t, s.Task.Hash(), s.History[0].TaskHash, "seed %d", seed)

		checkBuilt(t, seed, s)
		listed := map[triple]bool{}
		for _, e := range s.Task.Effects {
			listed[triple{e.Service, e.Op, e.BusinessKey}] = true
		}
		require.Len(t, listed, len(s.Task.Effects), "seed %d: a key is listed twice", seed)
		require.Equal(t, len(s.draws.keys), len(s.Task.Effects), "seed %d", seed)
		for i, e := range s.Task.Effects {
			assert.Equal(t, s.draws.keys[i], keyDraw{triple{e.Service, e.Op, e.BusinessKey}, e.Expected}, "seed %d: task key", seed)
		}
		runs := map[string]string{}
		for _, r := range s.Ledger.Requests {
			runs[r.RequestID] = r.RunID
		}
		require.Len(t, s.labels, len(s.Ledger.Effects))
		for i, e := range s.Ledger.Effects {
			own, late := runs[e.RequestID] == runID, e.CommittedAt.After(quiescedAt)
			isListed := listed[triple{e.Service, e.Op, e.BusinessKey}]
			switch s.labels[i] {
			case counted:
				assert.True(t, own && !late && isListed, "seed %d row %d", seed, i)
			case afterQuiet:
				assert.True(t, own && late, "seed %d row %d", seed, i)
			case foreign:
				assert.False(t, own, "seed %d row %d", seed, i)
			case held:
				assert.True(t, own && slices.ContainsFunc(s.Ledger.Requests, func(r ledger.RequestRow) bool {
					return r.RequestID == e.RequestID && r.Outcome == ledger.OutcomePending
				}), "seed %d row %d", seed, i)
			case unlisted:
				assert.True(t, own && !late && !isListed, "seed %d row %d", seed, i)
			}
		}
	}
}

// the review's floor: a shape rarer than 1 percent is as good as untested
func TestGenerator_WhenRunAtScale_HitsEveryShapeInOnePercentOfCases(t *testing.T) {
	const cases, floor = 10_000, 100
	gen := rapid.Custom(buildScenario)
	hits := map[string]int{}
	for seed := range cases {
		for name, hit := range shapes(gen.Example(seed)) {
			if hit {
				hits[name]++
			} else {
				hits[name] += 0
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(hits)) {
		t.Logf("%5d %s", hits[name], name)
		assert.GreaterOrEqual(t, hits[name], floor, name)
	}
}
