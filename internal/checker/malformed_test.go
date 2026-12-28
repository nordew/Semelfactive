package checker_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// The generator builds only well formed cases, so it never reaches the input
// checks of the oracles. The readers refuse such input first; an oracle handed
// it anyway must give no verdict.

var malformedAt = time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)

// wellFormed is one lost effect: charge-once wants one and the ledger is empty
func wellFormed() checker.Case {
	event := func(typ history.Type) history.Event { return history.Event{Type: typ, RunID: "r1"} }
	start, quiesced := event(history.RunStart), event(history.Quiesced)
	start.Fault = string(ledger.FaultNone)
	quiesced.LedgerTime = malformedAt
	return checker.Case{
		Task: tasks.Task{Name: "charge-once", Effects: []tasks.Effect{
			{Service: "billing", Op: "charge", BusinessKey: "k0", Expected: 1},
		}},
		History: []history.Event{start, quiesced, event(history.RunEnd)},
	}
}

func refusesInput(t *testing.T, grade func(checker.Case) (checker.Verdict, error), c checker.Case) {
	t.Helper()
	var v checker.Verdict
	var err error
	require.NotPanics(t, func() { v, err = grade(c) })
	require.Error(t, err)
	// bad input is not a run that has yet to quiesce
	assert.NotErrorIs(t, err, checker.ErrNotQuiesced)
	assert.Equal(t, checker.Verdict{}, v)
}

func TestOracles_WhenTheHistoryDoesNotStartWithRunStart_GiveNoVerdict(t *testing.T) {
	oracles := map[string]func(checker.Case) (checker.Verdict, error){
		"grade.go":            checker.Grade,
		"oracle_porcupine.go": checker.PorcupineGrade,
	}
	histories := map[string]func([]history.Event) []history.Event{
		"nil":               func([]history.Event) []history.Event { return nil },
		"empty":             func([]history.Event) []history.Event { return []history.Event{} },
		"run_start is gone": func(h []history.Event) []history.Event { return h[1:] },
	}
	for name, grade := range oracles {
		for shape, spoil := range histories {
			t.Run(name+"/"+shape, func(t *testing.T) {
				c := wellFormed()
				c.History = spoil(c.History)

				refusesInput(t, grade, c)
			})
		}
	}
}

// grade.go leaves these to the history reader and the task loader
func TestPorcupineGrade_WhenTheCaseBreaksTheContract_GivesNoVerdict(t *testing.T) {
	tests := []struct {
		name  string
		spoil func(*checker.Case)
	}{
		{"run_start without run_id", func(c *checker.Case) {
			for i := range c.History {
				c.History[i].RunID = ""
			}
		}},
		{"run_start without fault", func(c *checker.Case) { c.History[0].Fault = "" }},
		{"quiesced twice", func(c *checker.Case) { c.History = append(c.History, c.History[1]) }},
		{"quiesced without ledger_time", func(c *checker.Case) { c.History[1].LedgerTime = time.Time{} }},
		{"task lists a key twice", func(c *checker.Case) { c.Task.Effects = append(c.Task.Effects, c.Task.Effects[0]) }},
		{"task expects 0", func(c *checker.Case) { c.Task.Effects[0].Expected = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := wellFormed()
			tt.spoil(&c)

			refusesInput(t, checker.PorcupineGrade, c)
		})
	}
}

// the porcupine oracle's own limit of 20,000 effect rows in one run
const porcupineRowLimit = 20_000

// withRows is the lost case given n effect rows of one committed request
func withRows(n int) checker.Case {
	const id = "00000000-0000-4000-8000-000000000001"
	c := wellFormed()
	c.Ledger.Requests = []ledger.RequestRow{{RequestID: id, RunID: "r1", Outcome: ledger.OutcomeCommitted}}
	c.Ledger.Effects = make([]ledger.EffectRow, n)
	for i := range c.Ledger.Effects {
		c.Ledger.Effects[i] = ledger.EffectRow{
			Seq: int64(i + 1), Service: "billing", Op: "charge", BusinessKey: "k0", RequestID: id, CommittedAt: malformedAt,
		}
	}
	return c
}

func TestPorcupineGrade_WhenARunHasAsManyRowsAsItTakes_Grades(t *testing.T) {
	v, err := checker.PorcupineGrade(withRows(porcupineRowLimit))

	require.NoError(t, err)
	assert.Equal(t, checker.Verdict{Duplicate: true}, v)
}

func TestPorcupineGrade_WhenARunHasOneRowMoreThanItTakes_GivesNoVerdict(t *testing.T) {
	refusesInput(t, checker.PorcupineGrade, withRows(porcupineRowLimit+1))
}

// the base of the rows above is itself gradable, so each row fails for its spoil
func TestOracles_WhenTheLedgerIsEmptyAndOneEffectIsExpected_SayLost(t *testing.T) {
	for name, grade := range map[string]func(checker.Case) (checker.Verdict, error){
		"grade.go":            checker.Grade,
		"oracle_porcupine.go": checker.PorcupineGrade,
	} {
		t.Run(name, func(t *testing.T) {
			v, err := grade(wellFormed())

			require.NoError(t, err)
			assert.Equal(t, checker.Verdict{Lost: true}, v)
		})
	}
}
