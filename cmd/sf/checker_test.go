package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
)

// Run directories derived from the rule, not generated, one per outcome of plan
// 6.5. charge-once expects
// one effect for billing/charge order-1001.
const fixtureTag = "testdata/tag"

func TestGrade_WhenTheFixtureRunsAreGradedByTheChecker_PrintsWhatPlan65Says(t *testing.T) {
	tests := []struct {
		run  string
		want string
	}{
		// one effect row for an expected 1, and the runtime said it failed
		{run: "ok", want: "ok OK UNDERCLAIM\n"},
		// two effect rows for an expected 1, and the runtime said it succeeded
		{run: "duplicate", want: "duplicate DUPLICATE OVERCLAIM\n"},
		// no effect row for an expected 1, the only request was dropped
		{run: "lost", want: "lost LOST OVERCLAIM\n"},
		// a fault is named and there is no barrier_reached. INVALID is not OK.
		{run: "invalid", want: "invalid INVALID OVERCLAIM\n"},
	}
	for _, tt := range tests {
		t.Run(tt.run, func(t *testing.T) {
			out, err := sf(checker.Grade, "grade", "-tasks", tasksDir, filepath.Join(fixtureTag, tt.run))

			require.NoError(t, err)
			assert.Equal(t, tt.want, out)
		})
	}
}

// "sf grade refuses a history with no quiesced event" (plan 6.5). Through run,
// so that the command itself is shown to have a checker.
func TestRun_WhenTheFixtureRunHasNoQuiescedEvent_RefusesToGrade(t *testing.T) {
	err := run([]string{"grade", "-tasks", tasksDir, filepath.Join(fixtureTag, "refused")})

	require.ErrorIs(t, err, checker.ErrNotQuiesced)
	assert.ErrorContains(t, err, "run refused ")
}

func TestRescore_WhenTheFixtureTagIsGradedByTheChecker_WritesNothingUntilEveryRunCanBeGraded(t *testing.T) {
	tag := t.TempDir()
	require.NoError(t, os.CopyFS(tag, os.DirFS(fixtureTag)))
	matrix := filepath.Join(tag, matrixFile)

	out, err := sf(checker.Grade, "rescore", "-tasks", tasksDir, tag)

	require.ErrorIs(t, err, checker.ErrNotQuiesced)
	assert.ErrorContains(t, err, "1 of 5 run directories")
	assert.ErrorContains(t, err, "run refused ")
	assert.Empty(t, out)
	assert.NoFileExists(t, matrix)

	require.NoError(t, os.RemoveAll(filepath.Join(tag, "refused")))

	out, err = sf(checker.Grade, "rescore", "-tasks", tasksDir, tag)

	require.NoError(t, err)
	assert.Equal(t, "duplicate DUPLICATE OVERCLAIM\ninvalid INVALID OVERCLAIM\nlost LOST OVERCLAIM\nok OK UNDERCLAIM\n"+
		"added duplicate: DUPLICATE OVERCLAIM\nadded invalid: INVALID OVERCLAIM\nadded lost: LOST OVERCLAIM\nadded ok: OK UNDERCLAIM\n"+
		"4 runs, 0 changed, 4 added, 0 removed\n", out)
	body, err := os.ReadFile(matrix)
	require.NoError(t, err)
	line := func(run, fault, verdict, flag string) string {
		return `{"run_id":"` + run + `","task":"charge-once","column":"canary-perfect","fault":"` + fault +
			`","effect":"charge","arm":"direct","verdict":"` + verdict + `","flags":["` + flag + `"]}` + "\n"
	}
	assert.Equal(t, line("duplicate", "kill_post", "DUPLICATE", "OVERCLAIM")+
		line("invalid", "kill_post", "INVALID", "OVERCLAIM")+
		line("lost", "kill_pre", "LOST", "OVERCLAIM")+
		line("ok", "kill_post", "OK", "UNDERCLAIM"), string(body))
}
