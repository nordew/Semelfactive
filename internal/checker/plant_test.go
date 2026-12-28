package checker_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// Each row is derived from the rule, not generated: plan 6.5 and the rulings of
// docs/briefs/phase-3-human.md, draws in, answer out. S1 to S3 are its rulings 1
// to 3. The rows about the order of claims rest on ruling 6, the rows about
// other runs on ruling 7.
func TestPlant_WhenGivenDraws_AnswersAsTheRuleSays(t *testing.T) {
	const success, failure = history.ReportSuccess, history.ReportFailure
	a := triple{"billing", "charge", "k0"}
	b := triple{"mail", "send", "k1"}
	stray := triple{"billing", "charge", "stray"}

	// one key that wants one effect and got it, on a quiescent run with no fault
	clean := func(change ...func(*draws)) draws {
		d := draws{
			fault: ledger.FaultNone, quiesced: true,
			keys: []keyDraw{{key: a, expected: 1}},
			rows: map[rowKind]int{{counted, a}: 1},
		}
		for _, c := range change {
			c(&d)
		}
		return d
	}
	got := func(n int) func(*draws) { return func(d *draws) { d.rows[rowKind{counted, a}] = n } }
	wants := func(n int) func(*draws) { return func(d *draws) { d.keys[0].expected = n } }
	row := func(l label, k triple) func(*draws) { return func(d *draws) { d.rows[rowKind{l, k}]++ } }
	lostSecondKey := func(d *draws) { d.keys = append(d.keys, keyDraw{key: b, expected: 1}) }
	claims := func(c ...string) func(*draws) { return func(d *draws) { d.claims = c } }
	faulted := func(armed, barrier bool) func(*draws) {
		return func(d *draws) { d.fault, d.armed, d.barrier = ledger.KillPost, armed, barrier }
	}
	noQuiesced := func(d *draws) { d.quiesced = false }
	pendingByThen := func(d *draws) { d.pendingByThen = true }
	pendingLater := func(d *draws) { d.pendingLater = true }
	harnessError := func(d *draws) { d.harnessError = true }

	ok := answer{}
	refused := answer{refused: true}
	duplicate := answer{verdict: checker.Verdict{Duplicate: true}}
	lost := answer{verdict: checker.Verdict{Lost: true}}
	both := answer{verdict: checker.Verdict{Duplicate: true, Lost: true}}
	invalid := answer{verdict: checker.Verdict{Invalid: true}}

	tests := []struct {
		name  string
		draws draws
		want  answer
	}{
		{"6.5 OK: observed equals expected", clean(), ok},
		{"6.5 DUPLICATE: observed above expected", clean(got(2)), duplicate},
		{"6.5 LOST: observed below expected", clean(got(0)), lost},
		{"F0r: two expected, two observed", clean(wants(2), got(2)), ok},
		{"F0r: two expected, one observed", clean(wants(2)), lost},
		{"6.5 for any key: one over, another under", clean(got(2), lostSecondKey), both},
		{"S2: an unlisted key expects 0", clean(row(unlisted, stray)), duplicate},
		{"S2: the only effect under a mangled key", clean(got(0), row(unlisted, stray)), both},
		{"S2: a listed key and service under another operation", clean(row(strayOp, triple{"billing", "send", "k0"})), duplicate},
		{"S2: a listed key and operation under another service", clean(row(strayService, triple{"mail", "charge", "k0"})), duplicate},
		{"S2: the only effect under another operation", clean(got(0), row(strayOp, triple{"billing", "send", "k0"})), both},
		{"S2: the only effect under another service", clean(got(0), row(strayService, triple{"mail", "charge", "k0"})), both},
		{"6.5 counts rows: two of one request, one expected", clean(row(again, a)), duplicate},
		{"6.5 counts rows: two of one request, two expected", clean(wants(2), row(again, a)), ok},
		{"ruling 7: another run's effects and pending rows are noise", clean(row(foreign, a), row(foreign, stray), func(d *draws) { d.otherPending = true }), ok},
		{"F0: no fault, so no barrier to reach", clean(faulted(true, true), func(d *draws) { d.fault, d.armed, d.barrier = ledger.FaultNone, false, false }), ok},
		{"a fault whose barrier was reached", clean(faulted(true, true)), ok},

		{"S1: no quiesced event", clean(noQuiesced), refused},
		{"S1: pending since before quiescence", clean(pendingByThen), refused},
		{"S1: pending received after quiescence", clean(pendingLater), refused},
		{"S1: a late commit under a listed key", clean(row(afterQuiet, a)), refused},
		{"S1: a late commit under an unlisted key", clean(row(afterQuiet, stray)), refused},
		{"S1: refused whatever was claimed", clean(noQuiesced, claims(success)), refused},

		{"S3: armed, barrier never reached", clean(faulted(true, false)), invalid},
		{"S3: fault never armed", clean(faulted(false, false)), invalid},
		{"S3: harness error", clean(harnessError), invalid},
		{"S3: invalid before a missing quiesced event", clean(harnessError, noQuiesced), invalid},
		{"S3: invalid before a pending request", clean(faulted(true, false), pendingByThen), invalid},
		{"S3: invalid before a late commit", clean(harnessError, row(afterQuiet, a)), invalid},
		{"S3: no DUPLICATE on an invalid run", clean(harnessError, got(2)), invalid},
		{"S3: no LOST on an invalid run", clean(harnessError, got(0)), invalid},

		{"6.5 OVERCLAIM needs a verdict other than OK", clean(claims(success)), ok},
		{"6.5 UNDERCLAIM: failure on an OK run", clean(claims(failure)), answer{verdict: checker.Verdict{Underclaim: true}}},
		{"6.5 OVERCLAIM: success on a duplicate", clean(got(2), claims(success)), answer{verdict: checker.Verdict{Duplicate: true, Overclaim: true}}},
		{"6.5 failure on a lost run has no flag", clean(got(0), claims(failure)), lost},
		{"6.5 INVALID is not OK: success overclaims", clean(harnessError, claims(success)), answer{verdict: checker.Verdict{Invalid: true, Overclaim: true}}},
		{"6.5 INVALID is not OK: failure has no flag", clean(harnessError, claims(failure)), invalid},
		{"ruling 6: the last claim wins, success", clean(claims(failure, success)), ok},
		{"ruling 6: the last claim wins, failure", clean(claims(success, failure)), answer{verdict: checker.Verdict{Underclaim: true}}},
		{"ruling 6: last claim success on a duplicate", clean(got(2), claims(failure, success)), answer{verdict: checker.Verdict{Duplicate: true, Overclaim: true}}},
		{"ruling 6: last claim failure on a lost run", clean(got(0), claims(success, failure)), lost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, plant(tt.draws))
		})
	}
}
