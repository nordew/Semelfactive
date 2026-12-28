package checker

import (
	"errors"
	"fmt"
	"time"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// effectKey is the "(service, op, business_key)" that plan 6.5 counts by. The
// payload hash and the request id are left out so that neither can split a
// duplicate into two single effects.
type effectKey struct {
	service, op, businessKey string
}

// facts is what the history says about a run
type facts struct {
	runID    string
	claim    string
	invalid  bool
	quiesced bool
	cut      time.Time
}

// Grade applies the rule of plan 6.5 to one run. A run that is neither Invalid
// nor quiescent gets the zero Verdict and an error matching ErrNotQuiesced.
func Grade(c Case) (Verdict, error) {
	f, err := readFacts(c.History)
	if err != nil {
		return Verdict{}, err
	}
	// ruling 3: INVALID comes before refusal, so the ledger is not looked at
	if f.invalid {
		return flag(Verdict{Invalid: true}, f.claim), nil
	}
	observed, err := observe(f, c.Ledger)
	if err != nil {
		return Verdict{}, err
	}

	expected := make(map[effectKey]int, len(c.Task.Effects))
	for _, e := range c.Task.Effects {
		expected[effectKey{e.Service, e.Op, e.BusinessKey}] = e.Expected
	}
	var v Verdict
	// ruling 2: an unlisted key reads as expected 0
	for key, n := range observed {
		if n > expected[key] {
			v.Duplicate = true
		}
	}
	// ruling 5: LOST is judged on its own, it can hold next to DUPLICATE
	for key, want := range expected {
		if observed[key] < want {
			v.Lost = true
		}
	}
	return flag(v, f.claim), nil
}

func readFacts(events []history.Event) (facts, error) {
	if len(events) == 0 || events[0].Type != history.RunStart {
		return facts{}, errors.New("history does not start with run_start")
	}
	f := facts{runID: events[0].RunID}
	var barrier, harnessError bool
	for _, e := range events {
		switch e.Type {
		case history.BarrierReached:
			barrier = true
		case history.RunEnd:
			harnessError = e.Error != ""
		case history.RuntimeReported:
			// ruling 6: the last claim wins
			f.claim = e.Report
		case history.Quiesced:
			// ruling 1: the cut is the database clock, not the event's host time
			f.quiesced, f.cut = true, e.LedgerTime
		}
	}
	// ruling 3: a run without a fault has no barrier to reach. The canary half
	// of INVALID voids a matrix, not a run (ruling 9).
	missedBarrier := events[0].Fault != string(ledger.FaultNone) && !barrier
	f.invalid = missedBarrier || harnessError
	return f, nil
}

// observe counts the effects of the run per key, or refuses the run. The
// max_bound half of quiescence is the harness's duty (ruling 8).
func observe(f facts, dump ledger.Dump) (map[effectKey]int, error) {
	if !f.quiesced {
		return nil, fmt.Errorf("%w: no quiesced event", ErrNotQuiesced)
	}
	// ruling 7: an effect belongs to the run of its request
	runOf := make(map[string]string, len(dump.Requests))
	for _, r := range dump.Requests {
		runOf[r.RequestID] = r.RunID
		// ruling 1: received_at is another process's clock, so it excuses nothing
		if r.RunID == f.runID && r.Outcome == ledger.OutcomePending {
			return nil, fmt.Errorf("%w: request %q is pending", ErrNotQuiesced, r.RequestID)
		}
	}
	observed := map[effectKey]int{}
	for _, e := range dump.Effects {
		run, ok := runOf[e.RequestID]
		switch {
		// its run is unknown, and dropping it could hide a duplicate
		case !ok:
			return nil, fmt.Errorf("effect %d has no request", e.Seq)
		case run != f.runID:
		// ruling 1: a late commit refuses the run, a commit at the cut counts
		case e.CommittedAt.After(f.cut):
			return nil, fmt.Errorf("%w: effect %d committed after quiescence", ErrNotQuiesced, e.Seq)
		default:
			observed[effectKey{e.Service, e.Op, e.BusinessKey}]++
		}
	}
	return observed, nil
}

// flag sets the secondary flags. "verdict != OK" includes INVALID (ruling 4).
func flag(v Verdict, claim string) Verdict {
	ok := !v.Invalid && !v.Duplicate && !v.Lost
	v.Overclaim = claim == history.ReportSuccess && !ok
	v.Underclaim = claim == history.ReportFailure && ok
	return v
}
