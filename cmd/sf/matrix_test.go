package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/baseline"
	"github.com/nordew/semelfactive/internal/history"
)

const matrixPrereg = `n: 2
columns: canary-give-up, langgraph, pydantic
faults: none, kill_pre, zombie
effects: charge
- guess: langgraph | none | charge | OK | w
- guess: langgraph | kill_pre | charge | OK | w
- observed: langgraph | zombie | charge | DUPLICATE | w
- extrapolated: pydantic | none | charge | DUPLICATE | w
- guess: pydantic | kill_pre | charge | DUPLICATE | w
`

// runs of a cell as sf rescore writes them, with their directories
type graded struct{ column, fault, verdict, flags string }

func tagOf(t *testing.T, runs []graded) (root, tag string) {
	t.Helper()
	root = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, baseline.File), []byte(matrixPrereg), 0o600))
	tag = filepath.Join(root, "results", "t")
	var matrix strings.Builder
	for i, r := range runs {
		writeHistory(t, filepath.Join(tag, fmt.Sprintf("run-%d", i)), fmt.Sprintf("r%02d", i))
		task, fault := "charge-once", r.fault
		flags := []string{}
		if r.flags != "" {
			flags = []string{r.flags}
		}
		line, err := json.Marshal(record{
			RunID: fmt.Sprintf("r%02d", i), Task: task, Column: r.column, Fault: fault,
			Effect: "charge", Arm: "direct", Verdict: r.verdict, Flags: flags,
		})
		require.NoError(t, err)
		matrix.Write(append(line, '\n'))
	}
	require.NoError(t, os.WriteFile(filepath.Join(tag, matrixFile), []byte(matrix.String()), 0o600))
	return root, tag
}

// writeHistory is a finished run's history, which the matrix reads the id from
func writeHistory(t *testing.T, dir, id string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	f, err := os.Create(filepath.Join(dir, history.File))
	require.NoError(t, err)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	w := history.NewWriter(f)
	require.NoError(t, w.Write(history.Event{Type: history.RunStart, RunID: id, Time: at, Seq: 1, Actor: "harness", Task: "charge-once", TaskHash: "h", Column: "c", Fault: "none", Effect: "charge", Arm: "direct"}))
	require.NoError(t, w.Write(history.Event{Type: history.RunEnd, RunID: id, Time: at, Seq: 2, Actor: "harness"}))
	require.NoError(t, errors.Join(w.Close(), f.Close()))
}

func twice(column, fault, verdict string) []graded {
	return []graded{{column: column, fault: fault, verdict: verdict}, {column: column, fault: fault, verdict: verdict}}
}

func complete() []graded {
	var runs []graded
	for _, cell := range [][3]string{
		{"canary-give-up", "none", "OK"},
		{"canary-give-up", "kill_pre", "LOST"},
		{"langgraph", "none", "OK"},
		{"langgraph", "kill_pre", "DUPLICATE"},
		{"langgraph", "zombie", "OK"},
		{"pydantic", "none", "OK"},
		{"pydantic", "kill_pre", "DUPLICATE"},
	} {
		runs = append(runs, twice(cell[0], cell[1], cell[2])...)
	}
	return runs
}

func printed(t *testing.T, out, cell string) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, cell+": ") {
			return strings.TrimSuffix(line, "\n")
		}
	}
	require.FailNow(t, "no line for "+cell, out)
	return ""
}

func TestMatrix_WhenEveryCellIsThere_PrintsEachWithItsGuess(t *testing.T) {
	root, tag := tagOf(t, complete())

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	// 2 of 2: low = 2/(2+3.8415); 0 of 2: high = 3.8415/5.8415
	const two, none = "2 of 2 [0.342, 1.000]", "0 of 2 [0.000, 0.658]"
	assert.Equal(t, "canary-give-up kill_pre charge direct: 2 of 2 runs, INVALID 0, OK "+none+", DUPLICATE "+none+", LOST "+two+
		", OVERCLAIM 0, UNDERCLAIM 0, expected LOST, set aside 0", printed(t, out, "canary-give-up kill_pre charge direct"))
	assert.Equal(t, "langgraph none charge direct: 2 of 2 runs, INVALID 0, OK "+two+", DUPLICATE "+none+", LOST "+none+
		", OVERCLAIM 0, UNDERCLAIM 0, guess OK, set aside 0", printed(t, out, "langgraph none charge direct"))
	assert.True(t, strings.HasSuffix(printed(t, out, "langgraph kill_pre charge direct"), ", guess OK, surprise, set aside 0"))
	assert.True(t, strings.HasSuffix(printed(t, out, "pydantic kill_pre charge direct"), ", guess DUPLICATE, set aside 0"))
	assert.True(t, strings.HasSuffix(printed(t, out, "pydantic none charge direct"), ", extrapolated DUPLICATE, surprise, set aside 0"))
	// what was seen before the tag is no prediction: it is counted apart
	assert.True(t, strings.HasSuffix(printed(t, out, "langgraph zombie charge direct"), ", observed DUPLICATE, surprise, set aside 0"))
	assert.Equal(t, "pydantic zombie charge direct: n/a: persists nothing, so there is no run another process could take over",
		printed(t, out, "pydantic zombie charge direct"))
	assert.Contains(t, printed(t, out, "canary-give-up zombie charge direct"), "n/a: ")
	assert.Contains(t, out, "\n9 cells: 7 run, 2 n/a, 0 void, 0 missing, 0 short of N, 0 set aside\n"+
		"surprises: guess 1 of 3, extrapolated 1 of 1, observed 1 of 1. Only guess lines are predictions.\n")
}

func TestMatrix_WhenARunIsInvalidOrFlagged_CountsItApart(t *testing.T) {
	runs := complete()
	runs[4] = graded{column: "langgraph", fault: "none", verdict: "INVALID", flags: "OVERCLAIM"}
	runs[5] = graded{column: "langgraph", fault: "none", verdict: "OK", flags: "UNDERCLAIM"}
	root, tag := tagOf(t, runs)

	out, err := sf(nil, "matrix", "--root", root, tag)

	// a cell with an INVALID run is complete, at a reduced N
	require.NoError(t, err)
	assert.Contains(t, printed(t, out, "langgraph none charge direct"),
		"2 of 2 runs, INVALID 1, OK 1 of 1 [0.207, 1.000]")
	assert.Contains(t, printed(t, out, "langgraph none charge direct"), "OVERCLAIM 1, UNDERCLAIM 1, guess OK")
}

func TestMatrix_WhenTheMajorityIsNoVerdict_IsASurprise(t *testing.T) {
	runs := complete()
	runs[4].verdict = "DUPLICATE" // one of each: no majority
	root, tag := tagOf(t, runs)

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(printed(t, out, "langgraph none charge direct"), ", guess OK, surprise, set aside 0"))
}

func TestMatrix_WhenACellIsMissingShortOrVoid_FailsAfterPrintingEveryCell(t *testing.T) {
	for name, tt := range map[string]struct {
		change func([]graded) []graded
		want   error
		cell   string
		line   string
	}{
		"missing": {change: func(r []graded) []graded { return r[:12] }, want: errIncomplete,
			cell: "pydantic kill_pre charge direct", line: "pydantic kill_pre charge direct: MISSING, 0 of 2 runs, guess DUPLICATE"},
		"short": {change: func(r []graded) []graded { return r[:13] }, want: errIncomplete,
			cell: "pydantic kill_pre charge direct", line: ", SHORT"},
		"void": {change: func(r []graded) []graded { r[0].verdict = "DUPLICATE"; return r }, want: errVoid,
			cell: "canary-give-up none charge direct", line: ", VOID: expected OK"},
		"no valid canary run": {change: func(r []graded) []graded { r[0].verdict, r[1].verdict = "INVALID", "INVALID"; return r }, want: errVoid,
			cell: "canary-give-up none charge direct", line: ", VOID: expected OK"},
		"no valid run": {change: func(r []graded) []graded { r[4].verdict, r[5].verdict = "INVALID", "INVALID"; return r }, want: errNoValid,
			cell: "langgraph none charge direct", line: "guess OK, NO VALID RUNS"},
		"more runs than N": {change: func(r []graded) []graded {
			return append(r, graded{column: "langgraph", fault: "none", verdict: "OK"})
		}, want: errExtra, cell: "langgraph none charge direct", line: ", MORE THAN N"},
		"a cell of no grid": {change: func(r []graded) []graded {
			return append(r, graded{column: "temporal", fault: "none", verdict: "OK"})
		}, want: errExtra, cell: "temporal none charge direct", line: "not in the grid"},
	} {
		t.Run(name, func(t *testing.T) {
			root, tag := tagOf(t, tt.change(complete()))

			out, err := sf(nil, "matrix", "--root", root, tag)

			require.ErrorIs(t, err, tt.want)
			assert.Contains(t, printed(t, out, tt.cell), tt.line)
			assert.Contains(t, out, "langgraph none charge direct: ")
		})
	}
}

// the manifest is the grid the tag was planned with, a smoke tag's is smaller
func TestMatrix_WhenTheTagHasAManifest_UsesItsGrid(t *testing.T) {
	root, tag := tagOf(t, twice("canary-give-up", "kill_pre", "LOST"))
	grid := baseline.Grid{N: 2, Columns: []string{"canary-give-up"}, Faults: []string{"kill_pre"}, Effects: []string{"charge"}}
	require.NoError(t, baseline.RecordStart(tag, grid, baseline.Start{}))
	require.NoError(t, baseline.RecordRuns(tag, []string{"run-0", "run-1"}))

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	assert.Contains(t, out, "1 cells: 1 run, 0 n/a, 0 void, 0 missing, 0 short of N, 0 set aside\n")
}

// matrix.jsonl is read as it is, sf grades nothing here
func TestMatrix_WhenThereIsNoMatrixOrItIsStale_SaysToRescore(t *testing.T) {
	root, tag := tagOf(t, complete())
	require.NoError(t, os.MkdirAll(filepath.Join(tag, "run-new"), 0o755))
	f := &fixture{err: errors.New("graded")}

	_, err := sf(f.grade, "matrix", "--root", root, tag)

	require.ErrorIs(t, err, errStale)
	require.NoError(t, os.Remove(filepath.Join(tag, matrixFile)))
	_, err = sf(f.grade, "matrix", "--root", root, tag)
	require.ErrorIs(t, err, errStale)
	assert.Empty(t, f.calls)
}

// one INVALID canary run is excluded and counted apart, the cell is not void
func TestMatrix_WhenOneCanaryRunIsInvalid_IsNotVoid(t *testing.T) {
	runs := complete()
	runs[1].verdict = "INVALID"
	root, tag := tagOf(t, runs)

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	assert.Contains(t, printed(t, out, "canary-give-up none charge direct"), "INVALID 1, OK 1 of 1")
	assert.NotContains(t, printed(t, out, "canary-give-up none charge direct"), "VOID")
}

func TestMatrix_WhenARunDirectoryIsNotTheOneGraded_SaysToRescore(t *testing.T) {
	root, tag := tagOf(t, complete())
	// as many directories as before, one of them another run
	require.NoError(t, os.RemoveAll(filepath.Join(tag, "run-0")))
	writeHistory(t, filepath.Join(tag, "run-0"), "another")

	_, err := sf(nil, "matrix", "--root", root, tag)

	require.ErrorIs(t, err, errStale)
}

func TestMatrix_WhenRunsWereSetAside_CountsThemPerCellAndInTotal(t *testing.T) {
	root, tag := tagOf(t, complete())
	for _, name := range []string{"langgraph-none-charge-direct-001.1", "langgraph-none-charge-direct-001.2", "pydantic-none-charge-direct-002.1"} {
		require.NoError(t, os.MkdirAll(filepath.Join(baseline.AbortedDir(tag), name), 0o755))
	}

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(printed(t, out, "langgraph none charge direct"), ", set aside 2"))
	assert.True(t, strings.HasSuffix(printed(t, out, "pydantic none charge direct"), ", set aside 1"))
	assert.Contains(t, out, " 3 set aside\n")
}

// a baseline's guesses are the tagged ones, whatever the working tree says by then
func TestMatrix_WhenTheTagIsABaseline_ReadsTheTaggedPreregistration(t *testing.T) {
	root, built := tagOf(t, complete())
	tag := filepath.Join(root, "results", "baseline-v1")
	require.NoError(t, os.Rename(built, tag))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	git("init", "-q")
	git("add", baseline.File)
	git("commit", "-q", "-m", "prereg")

	_, err := sf(nil, "matrix", "--root", root, tag)
	require.ErrorIs(t, err, baseline.ErrNoPrereg)

	git("tag", "prereg-v1")
	_, err = sf(nil, "matrix", "--root", root, tag)
	require.ErrorIs(t, err, errNoManifest)

	grid := baseline.Grid{N: 2, Columns: []string{"canary-give-up", "langgraph", "pydantic"}, Faults: []string{"none", "kill_pre", "zombie"}, Effects: []string{"charge"}}
	head, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	require.NoError(t, baseline.RecordStart(tag, grid, baseline.Start{Commit: strings.TrimSpace(string(head))}))
	_, err = sf(nil, "matrix", "--root", root, tag)
	require.ErrorIs(t, err, baseline.ErrUnaccounted)

	var names []string
	for i := range complete() {
		names = append(names, fmt.Sprintf("run-%d", i))
	}
	require.NoError(t, baseline.RecordRuns(tag, names))
	// edited after the tag: N, and the guess that was wrong
	edited := strings.Replace(strings.Replace(matrixPrereg, "n: 2", "n: 3", 1), "| kill_pre | charge | OK |", "| kill_pre | charge | DUPLICATE |", 1)
	require.NoError(t, os.WriteFile(filepath.Join(root, baseline.File), []byte(edited), 0o600))

	out, err := sf(nil, "matrix", "--root", root, tag)

	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(printed(t, out, "langgraph kill_pre charge direct"), ", guess OK, surprise, set aside 0"))
	assert.Contains(t, out, "langgraph none charge direct: 2 of 2 runs")

	// the tag moved to the edited document after the runs were made
	git("add", baseline.File)
	git("commit", "-q", "-m", "edited")
	git("tag", "-f", "prereg-v1")
	_, err = sf(nil, "matrix", "--root", root, tag)
	require.ErrorIs(t, err, errMovedTag)
}
