package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/baseline"
)

// no docker, no git: the dry run of a preregistration must need neither
func noTools(t *testing.T) { t.Setenv("PATH", t.TempDir()) }

// the totals of the phase brief and of PREREGISTRATION.md
func TestBaseline_WhenDryRun_PrintsEveryCellAndTheTotals(t *testing.T) {
	noTools(t)
	results := t.TempDir()

	out, err := sf(nil, "baseline", "--root", "../..", "--results", results, "--dry-run")

	require.NoError(t, err)
	assert.Contains(t, out, "cell canary-perfect none charge direct: 0 of 20 runs\n")
	assert.Contains(t, out, "cell pydantic-temporal concurrent_resume release direct: 0 of 20 runs\n")
	assert.Contains(t, out, "n/a pydantic zombie send direct: persists nothing, so there is no run another process could take over\n")
	assert.Contains(t, out, "tag baseline-v1: 318 cells, 6360 runs, 42 n/a, 6360 runs to make\n")
	assert.Equal(t, 318, strings.Count(out, "\ncell ")+strings.Count(out[:5], "cell "))
	entries, err := os.ReadDir(results)
	require.NoError(t, err)
	assert.Empty(t, entries, "a dry run writes nothing")
}

func TestBaseline_WhenTheTagIsThePreregisteredOne_OffersNoWayAround(t *testing.T) {
	noTools(t)
	for _, extra := range [][]string{
		{"--unsafe-test"}, {"--n", "2"}, {"--columns", "canary-perfect"}, {"--faults", "none"}, {"--effects", "charge"},
	} {
		// on a case-insensitive disk another case is the same directory
		for _, tag := range []string{"baseline-v1", "Baseline-V1", "baseline-v2", "baseline-x"} {
			args := append([]string{"baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--tag", tag}, extra...)

			_, err := sf(nil, args...)

			require.ErrorIs(t, err, errRestricted, "%s %q", tag, extra)
		}
	}
}

// only baseline-vK names a matrix, the one prereg-vK registers
func TestBaseline_WhenABaselineTagHasNoNumber_IsRefused(t *testing.T) {
	noTools(t)
	for _, tag := range []string{"Baseline-V1", "baseline-x", "baseline-v0", "baseline-v1b", "baseline-"} {
		_, err := sf(nil, "baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--tag", tag)

		require.ErrorIs(t, err, errRestricted, "%q", tag)
	}
	_, err := sf(nil, "baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--tag", "baseline-v2")
	require.NoError(t, err)
}

// sf run has none of the runner's guards
func TestRun_WhenTheTagIsABaselines_Refuses(t *testing.T) {
	noTools(t)
	for _, tag := range []string{"baseline-v1", "Baseline-V2", "baseline-x", "baseline-v1.aborted"} {
		results := t.TempDir()

		_, err := sf(nil, "run", "--column", "canary-perfect", "--fault", "none", "--root", "../..", "--results", results, "--tag", tag)

		require.ErrorIs(t, err, errRunnerTag, "%q", tag)
		entries, err := os.ReadDir(results)
		require.NoError(t, err)
		assert.Empty(t, entries)
	}
}

func TestBaseline_WhenTheTagCouldBeThePreregisteredOneUnderAnotherSpelling_IsRefused(t *testing.T) {
	noTools(t)
	for _, tag := range []string{"", ".", "..", "./baseline-v1", "a/../baseline-v1", "baseline-v1/", "x.aborted"} {
		_, err := sf(nil, "baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--unsafe-test", "--tag", tag)

		require.ErrorIs(t, err, errBaselineUsage, "%q", tag)
	}
}

func TestBaseline_WhenNarrowedForASmokePass_PlansOnlyThat(t *testing.T) {
	noTools(t)

	out, err := sf(nil, "baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--tag", "smoke",
		"--n", "2", "--columns", "canary-perfect,canary-blind-retry,canary-give-up")

	require.NoError(t, err)
	// 3 canaries by 9 faults that mean something by 3 effects
	assert.Contains(t, out, "tag smoke: 81 cells, 162 runs, 27 n/a, 162 runs to make\n")

	for _, bad := range [][]string{{"--columns", "restate"}, {"--faults", "meteor"}, {"--effects", "refund"}, {"--n", "0"}, {"stray"}} {
		_, err := sf(nil, append([]string{"baseline", "--root", "../..", "--results", t.TempDir(), "--dry-run", "--tag", "smoke"}, bad...)...)

		require.Error(t, err, "%q", bad)
	}
}

// from a directory that is not a repository, with no tag to check
func TestBaseline_WhenTheTreeCannotBeChecked_StartsNothing(t *testing.T) {
	root := t.TempDir()
	body, err := os.ReadFile("../../" + baseline.File)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, baseline.File), body, 0o600))
	results := t.TempDir()

	_, err = sf(nil, "baseline", "--root", root, "--results", results)

	require.ErrorIs(t, err, baseline.ErrNoPrereg)
	entries, err := os.ReadDir(results)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// two runners on one tag would set each other's running runs aside
func TestLockTag_WhenTheTagIsBeingFilled_Refuses(t *testing.T) {
	tag := filepath.Join(t.TempDir(), "tag")

	unlock, err := lockTag(tag)
	require.NoError(t, err)
	_, err = lockTag(tag)
	require.ErrorIs(t, err, errRunning)
	unlock()

	unlock, err = lockTag(tag)
	require.NoError(t, err)
	unlock()
}
