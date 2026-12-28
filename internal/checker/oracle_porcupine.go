package checker

// The Porcupine oracle of plan 6.5.
//
// The history Porcupine checks has one operation per effect row of the run, in
// dump order and without overlap, carrying the row's (service, op,
// business_key) and request_id. The model's Partition splits it by that key, so
// every key is its own exactly-once register, whose state is the number of
// applies it has taken and whose capacity n is what the task expects, 0 for a
// key the task does not list.
//
// Exactly once is at most once and at least once, checked one at a time so that
// a duplicate under one key cannot hide a loss under another:
//
//   - at most once: an apply is legal only while the state is below n. An
//     illegal history is DUPLICATE.
//   - at least once: every apply is legal, and each listed key gets an audit,
//     the read at quiescence, after the last row. It is legal only when the state
//     has reached n. An illegal history is LOST.
//
// INVALID, the refusal of a run that is not quiescent and the claim flags are
// not properties of a register, so they are read straight from the case.

import (
	"errors"
	"fmt"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// Far above what a history without overlapping operations needs, so that only a
// stuck search meets it.
const porcTimeout = 10 * time.Second

// Porcupine remembers one bitset of the whole partition per operation it
// linearizes, so memory grows with the square of the rows of one key and the
// timeout does not limit it. This many rows cost about 50 MB, and a run that
// behaves has a handful.
const porcMaxRows = 20_000

type porcKey struct{ service, op, businessKey string }

type porcKind int

const (
	porcApply porcKind = iota
	porcAudit
)

type porcInput struct {
	kind      porcKind
	key       porcKey
	requestID string // of the effect row, none for an audit
}

// porcAppend places in after everything in h. The ledger commits effects at
// instants and applies commute, so no overlap is lost, and an overlap would make
// an illegal history exponential to refute.
func porcAppend(h []porcupine.Operation, in porcInput) []porcupine.Operation {
	at := int64(2 * len(h))
	return append(h, porcupine.Operation{Input: in, Call: at, Return: at + 1})
}

// porcPartition gives every key a register of its own.
func porcPartition(h []porcupine.Operation) [][]porcupine.Operation {
	var parts [][]porcupine.Operation
	index := map[porcKey]int{}
	for _, o := range h {
		k := o.Input.(porcInput).key
		i, seen := index[k]
		if !seen {
			i = len(parts)
			index[k] = i
			parts = append(parts, nil)
		}
		parts[i] = append(parts[i], o)
	}
	return parts
}

// porcModel is the register of one key. applyLegal says whether a register that
// expects n effects and has taken applied of them may take one more, auditLegal
// whether it may be read as complete.
func porcModel(expected map[porcKey]int, applyLegal, auditLegal func(applied, n int) bool) porcupine.Model {
	return porcupine.Model{
		Partition: porcPartition,
		Init:      func() any { return 0 },
		// Porcupine steps the partitions concurrently, expected is only read
		Step: func(state, input, _ any) (bool, any) {
			applied, in := state.(int), input.(porcInput)
			switch in.kind {
			case porcApply:
				return applyLegal(applied, expected[in.key]), applied + 1
			case porcAudit:
				return auditLegal(applied, expected[in.key]), applied
			}
			return false, applied
		},
	}
}

func porcAtMostOnce(expected map[porcKey]int) porcupine.Model {
	return porcModel(expected,
		func(applied, n int) bool { return applied < n },
		func(int, int) bool { return true })
}

func porcAtLeastOnce(expected map[porcKey]int) porcupine.Model {
	return porcModel(expected,
		func(int, int) bool { return true },
		func(applied, n int) bool { return applied >= n })
}

func porcLegal(model porcupine.Model, h []porcupine.Operation) (bool, error) {
	switch porcupine.CheckOperationsTimeout(model, h, porcTimeout) {
	case porcupine.Ok:
		return true, nil
	case porcupine.Illegal:
		return false, nil
	default:
		return false, fmt.Errorf("porcupine gave no answer within %v on %d operations", porcTimeout, len(h))
	}
}

// porcFacts is what the history says apart from effects.
type porcFacts struct {
	runID      string
	invalid    bool
	quiesced   bool
	ledgerTime time.Time
	claim      string
}

func porcReadHistory(events []history.Event) (porcFacts, error) {
	if len(events) == 0 || events[0].Type != history.RunStart {
		return porcFacts{}, errors.New("history does not start with run_start")
	}
	start := events[0]
	if start.RunID == "" || start.Fault == "" {
		return porcFacts{}, errors.New("run_start needs run_id and fault")
	}
	f := porcFacts{runID: start.RunID}
	barrier, harnessError := false, false
	for _, e := range events {
		if e.RunID != f.runID {
			return porcFacts{}, fmt.Errorf("history mixes runs %q and %q", f.runID, e.RunID)
		}
		switch e.Type {
		case history.BarrierReached:
			barrier = true
		case history.RunEnd:
			harnessError = harnessError || e.Error != ""
		case history.RuntimeReported:
			if e.Report != history.ReportSuccess && e.Report != history.ReportFailure {
				return porcFacts{}, fmt.Errorf("unknown report %q", e.Report)
			}
			f.claim = e.Report
		case history.Quiesced:
			if f.quiesced || e.LedgerTime.IsZero() {
				return porcFacts{}, errors.New("quiesced comes once and needs ledger_time")
			}
			f.quiesced, f.ledgerTime = true, e.LedgerTime
		}
	}
	// "none" is the fault name of a run that has no barrier to reach
	f.invalid = harnessError || (start.Fault != "none" && !barrier)
	return f, nil
}

// PorcupineGrade grades c by asking Porcupine whether the effects of the run are
// a history that exactly-once registers allow. A run that is not INVALID and not
// quiescent is refused with ErrNotQuiesced.
func PorcupineGrade(c Case) (Verdict, error) {
	facts, err := porcReadHistory(c.History)
	if err != nil {
		return Verdict{}, err
	}

	expected := map[porcKey]int{}
	for _, e := range c.Task.Effects {
		k := porcKey{e.Service, e.Op, e.BusinessKey}
		if _, twice := expected[k]; twice || e.Expected < 1 {
			return Verdict{}, fmt.Errorf("task lists %s/%s %q twice or expects less than 1", e.Service, e.Op, e.BusinessKey)
		}
		expected[k] = e.Expected
	}
	if len(expected) == 0 {
		return Verdict{}, errors.New("task lists no effects")
	}

	runOf := make(map[string]string, len(c.Ledger.Requests))
	pending := false
	for _, r := range c.Ledger.Requests {
		if _, twice := runOf[r.RequestID]; twice {
			return Verdict{}, fmt.Errorf("request %q is in the dump twice", r.RequestID)
		}
		runOf[r.RequestID] = r.RunID
		pending = pending || (r.RunID == facts.runID && r.Outcome == ledger.OutcomePending)
	}

	var applies []porcupine.Operation
	late := false
	for _, e := range c.Ledger.Effects {
		run, known := runOf[e.RequestID]
		if !known {
			return Verdict{}, fmt.Errorf("effect of request %q, which is not in the dump", e.RequestID)
		}
		if run != facts.runID {
			continue
		}
		applies = porcAppend(applies, porcInput{porcApply, porcKey{e.Service, e.Op, e.BusinessKey}, e.RequestID})
		late = late || e.CommittedAt.After(facts.ledgerTime)
	}

	// INVALID goes first: such a run is graded even when it never quiesced
	if facts.invalid {
		return Verdict{Invalid: true, Overclaim: facts.claim == history.ReportSuccess}, nil
	}
	if !facts.quiesced || pending || late {
		return Verdict{}, ErrNotQuiesced
	}

	if len(applies) > porcMaxRows {
		return Verdict{}, fmt.Errorf("run has %d effect rows, the porcupine oracle takes at most %d", len(applies), porcMaxRows)
	}
	once, err := porcLegal(porcAtMostOnce(expected), applies)
	if err != nil {
		return Verdict{}, fmt.Errorf("check duplicates: %w", err)
	}
	audited := applies
	for _, e := range c.Task.Effects {
		audited = porcAppend(audited, porcInput{kind: porcAudit, key: porcKey{e.Service, e.Op, e.BusinessKey}})
	}
	complete, err := porcLegal(porcAtLeastOnce(expected), audited)
	if err != nil {
		return Verdict{}, fmt.Errorf("check losses: %w", err)
	}
	v := Verdict{Duplicate: !once, Lost: !complete}

	ok := !v.Duplicate && !v.Lost
	v.Overclaim = facts.claim == history.ReportSuccess && !ok
	v.Underclaim = facts.claim == history.ReportFailure && ok
	return v, nil
}
