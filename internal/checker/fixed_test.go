package checker_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// Cases the generator does not build, each with the answer that
// docs/briefs/phase-3-human.md calls for. The task lists one key,
// billing/charge order-1, and the run is quiescent with no fault.

// quietCase holds one committed request with an effect row for each of written
func quietCase(expected int, written ...triple) checker.Case {
	const id = "00000000-0000-4000-8000-000000000001"
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	event := func(typ history.Type, seq uint64) history.Event {
		return history.Event{Type: typ, RunID: runID, Time: at, Seq: seq, Actor: "harness"}
	}
	start, quiesced := event(history.RunStart, 1), event(history.Quiesced, 2)
	start.Task, start.TaskHash, start.Fault = "fixed", "h", string(ledger.FaultNone)
	quiesced.LedgerTime = at.Add(time.Second)
	c := checker.Case{
		Task: tasks.Task{Name: "fixed", Effects: []tasks.Effect{
			{Service: "billing", Op: "charge", BusinessKey: "order-1", Expected: expected},
		}},
		History: []history.Event{start, quiesced, event(history.RunEnd, 3)},
		Ledger: ledger.Dump{Requests: []ledger.RequestRow{
			{RequestID: id, RunID: runID, ReceivedAt: at, Fault: ledger.FaultNone, Outcome: ledger.OutcomeCommitted},
		}},
	}
	for i, k := range written {
		c.Ledger.Effects = append(c.Ledger.Effects, ledger.EffectRow{
			Seq: int64(i + 1), Service: k.service, Op: k.op, BusinessKey: k.businessKey,
			PayloadHash: []byte{1}, RequestID: id, CommittedAt: at,
		})
	}
	return c
}

func TestOracles_WhenTheCaseIsFixed_AllGiveTheAnswerOfTheBrief(t *testing.T) {
	listed := triple{"billing", "charge", "order-1"}
	// "OK observed == expected for every key", observed counting effect rows
	ok := answer{}
	// ruling 2: the stray key expects 0 and got 1, the listed one got 0 of 1
	moved := answer{verdict: checker.Verdict{Duplicate: true, Lost: true}}
	tests := []struct {
		name string
		c    checker.Case
		want answer
	}{
		{"6.5 two rows of one request, two expected", quietCase(2, listed, listed), ok},
		{"S2 the only write under another business_key", quietCase(1, triple{"billing", "charge", "order-l"}), moved},
		{"S2 the only write under another op", quietCase(1, triple{"billing", "send", "order-1"}), moved},
		{"S2 the only write under another service", quietCase(1, triple{"mail", "charge", "order-1"}), moved},
	}

	query, err := os.ReadFile("oracle.sql")
	require.NoError(t, err)
	oracles := []oracle{
		blind("grade.go", checker.Grade),
		blind("oracle_porcupine.go", checker.PorcupineGrade),
		{"oracle.sql", sqlOracle{pool: newLedgerSchema(t), query: string(query)}.grade},
	}
	for _, tt := range tests {
		for _, o := range oracles {
			t.Run(tt.name+"/"+o.name, func(t *testing.T) {
				v, err := o.grade(tt.c, tt.want)

				got := answer{verdict: v, refused: errors.Is(err, checker.ErrNotQuiesced)}
				if !got.refused {
					require.NoError(t, err)
				}
				assert.Equal(t, tt.want, got)
			})
		}
	}
}
