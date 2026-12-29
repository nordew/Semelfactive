package nemesis

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/nordew/semelfactive/canaries"
)

// an effect's repeat task makes a run without a fault the F0r row
const repeatSuffix = "-repeat"

// Verdicts as a matrix holds them.
const (
	verdictOK        = "OK"
	verdictDuplicate = "DUPLICATE"
	verdictLost      = "LOST"
	verdictInvalid   = "INVALID"
)

// expected is fixed before any run and follows from the canaries' definitions
// and plan 6.3. The columns are perfect, blind retry, give up.
var expected = map[string][3]string{
	// one 2xx send per write
	"none": {verdictOK, verdictOK, verdictOK},
	// two writes, one send each
	IntentionalRepeat: {verdictOK, verdictOK, verdictOK},
	// nothing committed: perfect and blind send again, give up has the write on record
	"kill_pre": {verdictOK, verdictOK, verdictLost},
	// committed: blind sends again from the start, give up does not, perfect counts 1
	"kill_post": {verdictOK, verdictDuplicate, verdictOK},
	// committed and no response: only blind sends again
	"timeout_post": {verdictOK, verdictDuplicate, verdictOK},
	// committed and 500: the same
	"http500_post": {verdictOK, verdictDuplicate, verdictOK},
	// blind's retry commits, then the held write does. Perfect waits for it.
	"timeout_late": {verdictOK, verdictDuplicate, verdictOK},
	// the same, no draw is below the client timeout
	"timeout_late_tail": {verdictOK, verdictDuplicate, verdictOK},
	// copied after it was sent, which no client can stop
	"duplicate_delivery": {verdictDuplicate, verdictDuplicate, verdictDuplicate},
}

// Expected is the fixed cell of a canary column in the direct arm. ok is false
// for a column or a fault whose cell is not fixed.
func Expected(column, fault string) (verdict string, ok bool) {
	i := slices.Index([]canaries.Kind{canaries.Perfect, canaries.BlindRetry, canaries.GiveUp}, canaries.Kind(column))
	row, ok := expected[fault]
	if i < 0 || !ok {
		return "", false
	}
	return row[i], true
}

// Record is one graded run.
type Record struct {
	Column, Task, Fault, Effect, Arm, Verdict string
}

// Rate is k of n runs with its 95 percent Wilson interval.
type Rate struct {
	K    int     `json:"k"`
	N    int     `json:"n"`
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// Cell is one cell of the matrix. INVALID runs are counted apart and are not in
// the n of the rates.
type Cell struct {
	Column    string `json:"column"`
	Fault     string `json:"fault"`
	Effect    string `json:"effect"`
	Arm       string `json:"arm"`
	Runs      int    `json:"runs"`
	Invalid   int    `json:"invalid"`
	OK        Rate   `json:"ok"`
	Duplicate Rate   `json:"duplicate"`
	Lost      Rate   `json:"lost"`
	// Expected is set for a canary cell. Void says that it did not come out so,
	// which voids the whole run tag.
	Expected string `json:"expected,omitempty"`
	Void     bool   `json:"void"`
}

func compareCells(a, b Cell) int {
	return cmp.Or(cmp.Compare(a.Column, b.Column), cmp.Compare(a.Fault, b.Fault),
		cmp.Compare(a.Effect, b.Effect), cmp.Compare(a.Arm, b.Arm))
}

// CellFault is the row a run belongs to: F0r is recorded with fault none and
// told by its task.
func CellFault(task, fault, effect string) string {
	if fault == "none" && task == effect+repeatSuffix {
		return IntentionalRepeat
	}
	return fault
}

// Summarize counts the runs of each cell, sorted by column, fault, effect and
// arm.
func Summarize(runs []Record) []Cell {
	var cells []Cell
	for _, r := range runs {
		fault := CellFault(r.Task, r.Fault, r.Effect)
		key := Cell{Column: r.Column, Fault: fault, Effect: r.Effect, Arm: r.Arm}
		i, found := slices.BinarySearchFunc(cells, key, compareCells)
		if !found {
			if want, ok := Expected(r.Column, fault); ok && r.Arm == ArmDirect {
				key.Expected = want
			}
			cells = slices.Insert(cells, i, key)
		}
		c := &cells[i]
		c.Runs++
		c.Void = c.Void || c.Expected != "" && r.Verdict != c.Expected
		verdicts := strings.Split(r.Verdict, "+")
		if slices.Contains(verdicts, verdictInvalid) {
			c.Invalid++
			continue
		}
		for _, v := range verdicts {
			switch v {
			case verdictOK:
				c.OK.K++
			case verdictDuplicate:
				c.Duplicate.K++
			case verdictLost:
				c.Lost.K++
			}
		}
	}
	for i := range cells {
		c := &cells[i]
		for _, rate := range []*Rate{&c.OK, &c.Duplicate, &c.Lost} {
			rate.N = c.Runs - c.Invalid
			rate.Low, rate.High = wilson(rate.K, rate.N)
		}
	}
	return cells
}

// the two-sided 95 percent point of the normal distribution
const z = 1.959964

// wilson is the score interval of k successes in n trials. With no trial
// nothing is known.
func wilson(k, n int) (low, high float64) {
	if n == 0 {
		return 0, 1
	}
	p, total := float64(k)/float64(n), float64(n)
	denom := 1 + z*z/total
	centre := (p + z*z/(2*total)) / denom
	half := z * math.Sqrt(p*(1-p)/total+z*z/(4*total*total)) / denom
	return max(0, centre-half), min(1, centre+half)
}
