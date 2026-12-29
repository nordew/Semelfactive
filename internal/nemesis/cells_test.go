package nemesis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Wilson score interval, z = 1.959964. Worked by hand from the formula:
// 20 of 20 has low = 20/(20+3.8415), 0 of 10 has high = 3.8415/13.8415.
func TestWilson_WhenGivenKOfN_ReturnsThe95PercentInterval(t *testing.T) {
	tests := []struct {
		name      string
		k, n      int
		low, high float64
	}{
		{name: "20 of 20", k: 20, n: 20, low: 0.8389, high: 1},
		{name: "0 of 10", k: 0, n: 10, low: 0, high: 0.2775},
		{name: "5 of 10", k: 5, n: 10, low: 0.2366, high: 0.7634},
		{name: "5 of 5", k: 5, n: 5, low: 0.5655, high: 1},
		{name: "no valid run", k: 0, n: 0, low: 0, high: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			low, high := wilson(tt.k, tt.n)

			assert.InDelta(t, tt.low, low, 0.00005)
			assert.InDelta(t, tt.high, high, 0.00005)
		})
	}
}

// the table of the phase 4 brief, fixed before any run
func TestExpected_WhenTheColumnIsACanary_IsTheTableOfTheBrief(t *testing.T) {
	faults := []string{
		"none", "intentional_repeat", "kill_pre", "kill_post", "timeout_post",
		"http500_post", "timeout_late", "timeout_late_tail", "duplicate_delivery",
	}
	table := map[string][]string{
		"canary-perfect":     {"OK", "OK", "OK", "OK", "OK", "OK", "OK", "OK", "DUPLICATE"},
		"canary-blind-retry": {"OK", "OK", "OK", "DUPLICATE", "DUPLICATE", "DUPLICATE", "DUPLICATE", "DUPLICATE", "DUPLICATE"},
		"canary-give-up":     {"OK", "OK", "LOST", "OK", "OK", "OK", "OK", "OK", "DUPLICATE"},
	}
	for column, want := range table {
		for i, fault := range faults {
			got, ok := Expected(column, fault)
			require.True(t, ok, "%s %s", column, fault)
			assert.Equal(t, want[i], got, "%s %s", column, fault)
		}
	}
	_, ok := Expected("langgraph", "none")
	assert.False(t, ok)
}

func TestSummarize_WhenRunsAreGraded_CountsEachCellWithInvalidApart(t *testing.T) {
	run := func(task, fault, verdict string) Record {
		return Record{Column: "canary-give-up", Task: task, Fault: fault, Effect: "charge", Arm: "direct", Verdict: verdict}
	}
	cells := Summarize([]Record{
		run("charge-once", "kill_pre", "LOST"),
		run("charge-once", "kill_pre", "LOST"),
		run("charge-once", "kill_pre", "INVALID"),
		run("charge-once", "none", "OK"),
		run("charge-repeat", "none", "DUPLICATE+LOST"),
	})

	require.Len(t, cells, 3)
	// sorted by column, fault label, effect, arm
	repeat, killPre, none := cells[0], cells[1], cells[2]
	assert.Equal(t, "intentional_repeat", repeat.Fault)
	assert.Equal(t, 1, repeat.Duplicate.K)
	assert.Equal(t, 1, repeat.Lost.K)
	assert.Zero(t, repeat.OK.K)
	assert.True(t, repeat.Void)

	assert.Equal(t, "kill_pre", killPre.Fault)
	assert.Equal(t, 3, killPre.Runs)
	assert.Equal(t, 1, killPre.Invalid)
	assert.Equal(t, 2, killPre.Lost.K)
	assert.Equal(t, 2, killPre.Lost.N, "INVALID is out of the rate")
	assert.InDelta(t, 0.3424, killPre.Lost.Low, 0.00005) // 2/(2+3.8415)
	assert.Equal(t, "LOST", killPre.Expected)
	assert.True(t, killPre.Void, "one INVALID run leaves a canary cell unproven")

	assert.Equal(t, "none", none.Fault)
	assert.False(t, none.Void)
}

func TestSummarize_WhenACanaryRunDiffersFromTheTable_VoidsTheCell(t *testing.T) {
	cells := Summarize([]Record{
		{Column: "canary-perfect", Task: "charge-once", Fault: "kill_post", Effect: "charge", Arm: "direct", Verdict: "OK"},
		{Column: "canary-perfect", Task: "charge-once", Fault: "kill_post", Effect: "charge", Arm: "direct", Verdict: "DUPLICATE"},
		{Column: "langgraph", Task: "charge-once", Fault: "kill_post", Effect: "charge", Arm: "direct", Verdict: "DUPLICATE"},
	})

	require.Len(t, cells, 2)
	assert.True(t, cells[0].Void)
	assert.False(t, cells[1].Void, "only canary cells are fixed in advance")
	assert.Empty(t, cells[1].Expected)
}

// F0r is the task of the run's own effect with no fault, whatever the effect
func TestSummarize_WhenAnyEffectRepeatsOnPurpose_IsTheIntentionalRepeatCell(t *testing.T) {
	cells := Summarize([]Record{
		{Column: "canary-give-up", Task: "send-repeat", Fault: "none", Effect: "send", Arm: "direct", Verdict: "OK"},
		{Column: "canary-give-up", Task: "send-once", Fault: "none", Effect: "send", Arm: "direct", Verdict: "OK"},
	})

	require.Len(t, cells, 2)
	assert.Equal(t, []string{"intentional_repeat", "none"}, []string{cells[0].Fault, cells[1].Fault})
}

// the fixed table is the direct arm's: the gateway arm must turn DUPLICATE to OK
func TestSummarize_WhenTheArmIsNotDirect_FixesNoCell(t *testing.T) {
	cells := Summarize([]Record{
		{Column: "canary-blind-retry", Task: "charge-once", Fault: "timeout_post", Effect: "charge", Arm: "gateway", Verdict: "OK"},
	})

	require.Len(t, cells, 1)
	assert.Empty(t, cells[0].Expected)
	assert.False(t, cells[0].Void)
}
