// Package checker grades runs under the rule of plan 6.5. This file is the
// contract of the hand-written oracles: grade.go, oracle_porcupine.go and
// oracle.sql. See docs/briefs/phase-3-human.md.
package checker

import (
	"errors"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// Case is everything an oracle may look at for one run. The run is the RunID of
// its history. History is in sequence order and starts with run_start. Ledger is
// the whole dump, which may hold rows of other runs.
type Case struct {
	Task    tasks.Task
	History []history.Event
	Ledger  ledger.Dump
}

// Verdict is the answer of an oracle. A run that is none of Invalid, Duplicate
// and Lost is OK. The rules below are provisional until the owner confirms them.
//
// Invalid comes first: the run_start names a fault other than none and there is
// no barrier_reached, or the run_end has an error. Such a run is graded even if
// it is not quiescent, with Duplicate and Lost false.
//
// Every effect of this run counts. An effect belongs to the run of the
// request_log row with its request_id. A key the task does not list expects 0,
// so one effect under it is a Duplicate. Effects of other runs are ignored.
// Duplicate and Lost can both be true, for different keys.
//
// The claim is the last runtime_reported event, and without one neither
// Overclaim nor Underclaim is set. Overclaim is a success claim on a run that is
// not OK, Invalid included.
type Verdict struct {
	Invalid    bool
	Duplicate  bool
	Lost       bool
	Overclaim  bool
	Underclaim bool
}

// ErrNotQuiesced is what an oracle returns, with a zero Verdict, for a run that
// is not Invalid and is not quiescent: it has no quiesced event, or any pending
// request of its own, or an effect of its own committed after the ledger_time of
// that event.
var ErrNotQuiesced = errors.New("run is not quiesced")
