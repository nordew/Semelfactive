package checker_test

import (
	"errors"
	"flag"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/nordew/semelfactive/internal/checker"
)

// oracle is one grader behind the seam. The planted answer is there for the
// fixtures, blind keeps it away from a real grader.
type oracle struct {
	name  string
	grade func(checker.Case, answer) (checker.Verdict, error)
}

func blind(name string, grade func(checker.Case) (checker.Verdict, error)) oracle {
	return oracle{name, func(c checker.Case, _ answer) (checker.Verdict, error) { return grade(c) }}
}

// differential runs -rapid.checks generated cases through every oracle and
// fails with the shrunk case on which one of them does not give the planted
// answer. Oracles that all give it also agree with each other.
func differential(t rapid.TB, oracles ...oracle) {
	t.Helper()
	rapid.Check(t, func(t *rapid.T) {
		s := buildScenario(t)
		agreed := true
		var replies strings.Builder
		fmt.Fprintf(&replies, "  planted: %s\n", s.answer)
		for _, o := range oracles {
			v, err := o.grade(s.Case, s.answer)
			got := answer{verdict: v}
			switch {
			case errors.Is(err, checker.ErrNotQuiesced):
				got = answer{verdict: v, refused: true}
			case err != nil:
				t.Fatalf("oracle %s: %v\n%s", o.name, err, s.describe())
			}
			fmt.Fprintf(&replies, "  %s: %s\n", o.name, got)
			agreed = agreed && got == s.answer
		}
		if !agreed {
			t.Fatalf("oracles disagree\n%s%s", replies.String(), s.describe())
		}
	})
}

func (a answer) String() string {
	if a.refused {
		// ErrNotQuiesced comes with a zero Verdict, so anything else shows
		if a.verdict != (checker.Verdict{}) {
			return "refused, not quiesced, with a verdict: " + answer{verdict: a.verdict}.String()
		}
		return "refused, not quiesced"
	}
	var words []string
	for _, w := range []struct {
		set  bool
		name string
	}{
		{a.verdict.Invalid, "INVALID"},
		{a.verdict.Duplicate, "DUPLICATE"},
		{a.verdict.Lost, "LOST"},
		{a.verdict.Overclaim, "OVERCLAIM"},
		{a.verdict.Underclaim, "UNDERCLAIM"},
	} {
		if w.set {
			words = append(words, w.name)
		}
	}
	if !a.verdict.Invalid && !a.verdict.Duplicate && !a.verdict.Lost {
		words = append([]string{"OK"}, words...)
	}
	return strings.Join(words, " ")
}

// describe is the case in the order a reader checks it
func (s scenario) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "task keys (%d):\n", len(s.Task.Effects))
	for _, e := range s.Task.Effects {
		fmt.Fprintf(&b, "  %s/%s %s expected %d\n", e.Service, e.Op, e.BusinessKey, e.Expected)
	}
	b.WriteString("history:")
	for _, e := range s.History {
		b.WriteString(" " + string(e.Type))
		if extra := e.Fault + e.Report + e.Error; extra != "" {
			fmt.Fprintf(&b, "(%s)", extra)
		}
	}
	runs := map[string]string{}
	fmt.Fprintf(&b, "\nrequests (%d), times relative to quiescence:\n", len(s.Ledger.Requests))
	for _, r := range s.Ledger.Requests {
		runs[r.RequestID] = r.RunID
		fmt.Fprintf(&b, "  %s %s %s %s %s\n", short(r.RequestID), r.RunID, r.Fault, r.Outcome, r.ReceivedAt.Sub(quiescedAt))
	}
	fmt.Fprintf(&b, "effects (%d):\n", len(s.Ledger.Effects))
	for _, e := range s.Ledger.Effects {
		fmt.Fprintf(&b, "  %s/%s %s request %s %s committed %s payload %x\n",
			e.Service, e.Op, e.BusinessKey, short(e.RequestID), runs[e.RequestID], e.CommittedAt.Sub(quiescedAt), e.PayloadHash)
	}
	return b.String()
}

func short(requestID string) string { return requestID[len(requestID)-3:] }

// FIXTURES. Each starts from the planted answer and gets one thing wrong. None
// of them is a grader.

func plantedFixture(name string) oracle {
	return oracle{name, func(_ checker.Case, a answer) (checker.Verdict, error) {
		if a.refused {
			return checker.Verdict{}, checker.ErrNotQuiesced
		}
		return a.verdict, nil
	}}
}

// brokenFixture changes the planted verdict of a case that is not refused
func brokenFixture(name string, spoil func(checker.Case, *checker.Verdict)) oracle {
	right := plantedFixture(name)
	return oracle{name, func(c checker.Case, a answer) (checker.Verdict, error) {
		v, err := right.grade(c, a)
		if err == nil {
			spoil(c, &v)
		}
		return v, err
	}}
}

// the plan's example: effect rows grouped by request_id, so no group exceeds one
var perRequestIDFixture = brokenFixture("per-request-id", func(c checker.Case, v *checker.Verdict) {
	rows := map[string]int{}
	v.Duplicate = false
	for _, e := range c.Ledger.Effects {
		rows[e.RequestID]++
		v.Duplicate = v.Duplicate || rows[e.RequestID] > 1
	}
})

// recorder stands in for *testing.T, so that a failing run can be inspected
type recorder struct {
	failed bool
	out    strings.Builder
}

func (r *recorder) Helper()                         {}
func (r *recorder) Name() string                    { return "TestFixtureRun" }
func (r *recorder) Logf(format string, args ...any) { fmt.Fprintf(&r.out, format+"\n", args...) }
func (r *recorder) Log(args ...any)                 { fmt.Fprintln(&r.out, args...) }
func (r *recorder) Skipf(string, ...any)            { r.SkipNow() }
func (r *recorder) Skip(...any)                     { r.SkipNow() }
func (r *recorder) SkipNow()                        { runtime.Goexit() }
func (r *recorder) Errorf(format string, args ...any) {
	r.failed = true
	r.Logf(format, args...)
}
func (r *recorder) Error(args ...any)                 { r.failed = true; r.Log(args...) }
func (r *recorder) Fatalf(format string, args ...any) { r.Errorf(format, args...); r.FailNow() }
func (r *recorder) Fatal(args ...any)                 { r.Error(args...); r.FailNow() }
func (r *recorder) FailNow()                          { r.failed = true; runtime.Goexit() }
func (r *recorder) Fail()                             { r.failed = true }
func (r *recorder) Failed() bool                      { return r.failed }

// expectFailure runs the harness where a failure is the right result and
// returns what it reported
func expectFailure(t *testing.T, oracles ...oracle) string {
	t.Helper()
	// these failures are on purpose and must not leave files to replay
	before := flag.Lookup("rapid.nofailfile").Value.String()
	require.NoError(t, flag.Set("rapid.nofailfile", "true"))
	defer func() { require.NoError(t, flag.Set("rapid.nofailfile", before)) }()

	r := &recorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		differential(r, oracles...)
	}()
	<-done
	require.True(t, r.failed, "the harness passed:\n%s", r.out.String())
	out := r.out.String()
	require.NotContains(t, out, "flaky")
	return out
}

func TestDifferential_WhenOraclesGiveThePlantedAnswer_Passes(t *testing.T) {
	differential(t, plantedFixture("first"), plantedFixture("second"))
}

func TestDifferential_WhenDuplicatesAreCountedPerRequestID_ReportsTheSmallestCase(t *testing.T) {
	tests := []struct {
		name    string
		oracles []oracle
	}{
		{name: "line 1, against the planted answer alone", oracles: []oracle{perRequestIDFixture}},
		{name: "line 2, next to a correct oracle", oracles: []oracle{plantedFixture("correct"), perRequestIDFixture}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := expectFailure(t, tt.oracles...)

			assert.Contains(t, out, "planted: DUPLICATE\n")
			assert.Contains(t, out, "per-request-id: OK\n")
			// shrunk: one key that wants one effect and got two, and nothing else
			assert.Contains(t, out, "task keys (1):\n  billing/charge k0 expected 1\n")
			assert.Contains(t, out, "history: run_start(none) quiesced run_end\n")
			assert.Contains(t, out, "requests (2), times relative to quiescence:\n")
			assert.Contains(t, out, "effects (2):\n  billing/charge k0 request 001 run-graded committed 0s payload 00\n"+
				"  billing/charge k0 request 002 run-graded committed 0s payload 00\n")
		})
	}
}

func TestDifferential_WhenAnOracleIsBrokenElsewhere_ReportsWhatItGotWrong(t *testing.T) {
	tests := []struct {
		name string
		o    oracle
		want []string
	}{
		{
			name: "ignores what the runtime claimed",
			o: brokenFixture("no-claim", func(_ checker.Case, v *checker.Verdict) {
				v.Overclaim, v.Underclaim = false, false
			}),
			// the shrunk case may or may not keep a fault, so only the claim is asserted
			want: []string{"CLAIM\n", "no-claim: ", " runtime_reported("},
		},
		{
			name: "ignores the barrier and the harness error",
			o:    brokenFixture("no-invalid", func(_ checker.Case, v *checker.Verdict) { v.Invalid = false }),
			want: []string{"planted: INVALID\n", "no-invalid: OK\n"},
		},
		{
			name: "grades a run that is not quiesced",
			o: oracle{"never-refuses", func(_ checker.Case, a answer) (checker.Verdict, error) {
				return a.verdict, nil
			}},
			want: []string{"planted: refused, not quiesced\n", "never-refuses: OK\n"},
		},
		{
			name: "refuses and answers at the same time",
			o: oracle{"two-minded", func(_ checker.Case, a answer) (checker.Verdict, error) {
				if a.refused {
					return checker.Verdict{Lost: true}, checker.ErrNotQuiesced
				}
				return a.verdict, nil
			}},
			want: []string{"planted: refused, not quiesced\n", "two-minded: refused, not quiesced, with a verdict: LOST\n"},
		},
		{
			name: "cannot grade at all",
			o:    blind("down", func(checker.Case) (checker.Verdict, error) { return checker.Verdict{}, errors.New("connection lost") }),
			want: []string{"oracle down: connection lost", "task keys (1):"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := expectFailure(t, plantedFixture("correct"), tt.o)

			for _, want := range tt.want {
				assert.Contains(t, out, want)
			}
		})
	}
}
