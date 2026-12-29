package baseline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// writeRunDir makes a run directory the way a harness leaves it: finished,
// cut short (no run_end) or ended with an error
func writeRunDir(t *testing.T, dir, runError string, finished bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	f, err := os.Create(filepath.Join(dir, history.File))
	require.NoError(t, err)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	w := history.NewWriter(f)
	require.NoError(t, w.Write(history.Event{Type: history.RunStart, RunID: "r", Time: at, Seq: 1, Actor: "harness", Task: "charge-once", TaskHash: "h", Column: "c", Fault: "none", Effect: "charge", Arm: "direct"}))
	if finished {
		require.NoError(t, w.Write(history.Event{Type: history.RunEnd, RunID: "r", Time: at, Seq: 2, Actor: "harness", Error: runError}))
		require.NoError(t, ledger.WriteDump(dir, ledger.Dump{}))
	}
	require.NoError(t, f.Close())
}

func cellOf(column, fault string) Cell { return Cell{Key: Key{column, fault, "charge"}} }

func runDir(tag string, c Cell, index int) string {
	return filepath.Join(tag, c.RunName(index))
}

// fake records what the runner asks for and makes the runs it is asked for
type fake struct {
	t        *testing.T
	tag      string
	calls    []string
	fail     map[string]error
	verdicts map[string]string // per column
}

func (f *fake) run(_ context.Context, c Cell, indices []int) error {
	f.calls = append(f.calls, c.Column+" "+c.Fault+" "+indexList(indices))
	if err := f.fail[c.Column]; err != nil {
		return err
	}
	for _, i := range indices {
		writeRunDir(f.t, runDir(f.tag, c, i), "", true)
	}
	return nil
}

func (f *fake) grade(dir string) (string, error) {
	name := filepath.Base(dir)
	for column, v := range f.verdicts {
		if strings.HasPrefix(name, column+"-") {
			return v, nil
		}
	}
	return "OK", nil
}

func runner(t *testing.T, cells []Cell, n int) (*Runner, *fake) {
	t.Helper()
	f := &fake{t: t, tag: filepath.Join(t.TempDir(), "tag")}
	return &Runner{Tag: f.tag, N: n, Cells: cells, Run: f.run, Verdict: f.grade, Log: &strings.Builder{}}, f
}

func TestExecute_WhenACellHasSomeRuns_MakesOnlyTheMissingOnesAndOverwritesNone(t *testing.T) {
	cell := cellOf("langgraph", "kill_post")
	r, f := runner(t, []Cell{cell, {Key: Key{"pydantic", "zombie", "charge"}, NA: "no"}}, 3)
	require.NoError(t, RecordRuns(f.tag, []string{cell.RunName(1), cell.RunName(2)}))
	writeRunDir(t, runDir(f.tag, cell, 1), "", true)
	// an INVALID run is complete: it is not made again
	writeRunDir(t, runDir(f.tag, cell, 2), "barrier not reached", true)
	before, err := os.ReadFile(filepath.Join(runDir(f.tag, cell, 2), history.File))
	require.NoError(t, err)

	require.NoError(t, r.Execute(context.Background()))

	assert.Equal(t, []string{"langgraph kill_post 0"}, f.calls)
	after, err := os.ReadFile(filepath.Join(runDir(f.tag, cell, 2), history.File))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))

	f.calls = nil
	require.NoError(t, r.Execute(context.Background()))
	assert.Empty(t, f.calls, "a full cell is skipped")
}

func TestExecute_WhenARunWasCutShort_SetsItAsideAndMakesItAgain(t *testing.T) {
	cell := cellOf("langgraph", "none")
	r, f := runner(t, []Cell{cell}, 3)
	require.NoError(t, RecordRuns(f.tag, []string{cell.RunName(0), cell.RunName(1), cell.RunName(2)}))
	writeRunDir(t, runDir(f.tag, cell, 0), "", false)
	writeRunDir(t, runDir(f.tag, cell, 1), "interrupted: context canceled", true)
	require.NoError(t, os.MkdirAll(runDir(f.tag, cell, 2), 0o755)) // killed before the first line

	require.NoError(t, r.Execute(context.Background()))

	assert.Equal(t, []string{"langgraph none 0,1,2"}, f.calls)
	for i := range 3 {
		assert.DirExists(t, filepath.Join(f.tag+".aborted", cell.RunName(i)+".1"))
	}

	// a second stop of the same index keeps both
	require.NoError(t, os.RemoveAll(runDir(f.tag, cell, 0)))
	writeRunDir(t, runDir(f.tag, cell, 0), "", false)
	require.NoError(t, r.Execute(context.Background()))
	assert.DirExists(t, filepath.Join(f.tag+".aborted", cell.RunName(0)+".1"))
	assert.DirExists(t, filepath.Join(f.tag+".aborted", cell.RunName(0)+".2"))
}

func TestExecute_WhenACellFails_GoesOnAndReportsItAtTheEnd(t *testing.T) {
	r, f := runner(t, []Cell{cellOf("temporal", "none"), cellOf("claude", "none")}, 1)
	broken := errors.New("no docker")
	f.fail = map[string]error{"temporal": broken}

	err := r.Execute(context.Background())

	require.ErrorIs(t, err, broken)
	require.ErrorContains(t, err, "temporal none charge")
	assert.Equal(t, []string{"temporal none 0", "claude none 0"}, f.calls)
}

func TestExecute_WhenACanaryCellIsWrong_StopsThereAndAgainOnRestart(t *testing.T) {
	cells := []Cell{cellOf("canary-blind-retry", "kill_post"), cellOf("langgraph", "none")}
	r, f := runner(t, cells, 2)
	f.verdicts = map[string]string{"canary-blind-retry": "OK"} // the table says DUPLICATE

	err := r.Execute(context.Background())

	require.ErrorIs(t, err, ErrVoid)
	require.ErrorContains(t, err, "canary-blind-retry kill_post charge: run 1 is OK, expected DUPLICATE")
	assert.Equal(t, []string{"canary-blind-retry kill_post 0,1"}, f.calls)

	f.calls = nil
	require.ErrorIs(t, r.Execute(context.Background()), ErrVoid)
	assert.Empty(t, f.calls)
}

// B4: an INVALID run is excluded like any other. A canary cell is void on a
// valid run with another verdict, or with no valid run at all.
func TestVoid_WhenAskedOfACanaryCell_JudgesItsValidRuns(t *testing.T) {
	for name, tt := range map[string]struct {
		verdicts []string
		complete bool
		void     bool
	}{
		"all as fixed":             {[]string{"OK", "OK"}, true, false},
		"one invalid":              {[]string{"INVALID", "OK"}, true, false},
		"all invalid":              {[]string{"INVALID", "INVALID"}, true, true},
		"all invalid, not yet all": {[]string{"INVALID"}, false, false},
		"wrong beside invalid":     {[]string{"INVALID", "DUPLICATE"}, true, true},
		"wrong early":              {[]string{"LOST"}, false, true},
		"two verdicts at once":     {[]string{"DUPLICATE+LOST", "OK"}, true, true},
		"no run at all at the end": {nil, true, true},
		"no run yet":               {nil, false, false},
	} {
		_, void := Void("OK", tt.verdicts, tt.complete)

		assert.Equal(t, tt.void, void, name)
	}
}

func TestExecute_WhenACanaryRunIsInvalid_GoesOnUnlessNoneIsValid(t *testing.T) {
	cell := cellOf("canary-perfect", "none")
	r, f := runner(t, []Cell{cell, cellOf("langgraph", "none")}, 2)
	grade := r.Verdict
	r.Verdict = func(dir string) (string, error) {
		if filepath.Base(dir) == cell.RunName(0) {
			return "INVALID", nil
		}
		return grade(dir)
	}

	require.NoError(t, r.Execute(context.Background()))
	assert.Len(t, f.calls, 2)

	r, f = runner(t, []Cell{cell, cellOf("langgraph", "none")}, 2)
	f.verdicts = map[string]string{"canary-perfect": "INVALID"}
	err := r.Execute(context.Background())
	require.ErrorIs(t, err, ErrVoid)
	require.ErrorContains(t, err, "no valid run")
	assert.Len(t, f.calls, 1)
}

func TestExecute_WhenARunIsNotInTheManifest_Refuses(t *testing.T) {
	cell := cellOf("langgraph", "none")
	r, f := runner(t, []Cell{cell}, 2)
	writeRunDir(t, runDir(f.tag, cell, 0), "", true)

	err := r.Execute(context.Background())

	require.ErrorIs(t, err, ErrUnaccounted)
	require.ErrorContains(t, err, cell.RunName(0))
	assert.Empty(t, f.calls)
}

// the runs are recorded before they are made, so that a stop leaves none unknown
func TestExecute_WhenItMakesRuns_RecordsThemFirst(t *testing.T) {
	cell := cellOf("langgraph", "none")
	r, f := runner(t, []Cell{cell}, 2)
	var before []string
	inner := r.Run
	r.Run = func(ctx context.Context, c Cell, indices []int) error {
		m, _, err := ReadManifest(f.tag)
		require.NoError(t, err)
		before = m.Runs
		return inner(ctx, c, indices)
	}

	require.NoError(t, r.Execute(context.Background()))

	assert.Equal(t, []string{cell.RunName(0), cell.RunName(1)}, before)
}

// the tag cannot go on without the images it started with
func TestExecute_WhenAnImageIsGone_StopsEverything(t *testing.T) {
	r, f := runner(t, []Cell{cellOf("temporal", "none"), cellOf("claude", "none")}, 1)
	f.fail = map[string]error{"temporal": fmt.Errorf("x: %w", nemesis.ErrImageGone)}

	require.ErrorIs(t, r.Execute(context.Background()), nemesis.ErrImageGone)
	assert.Len(t, f.calls, 1)
}

// the first start builds, a restart only looks for what the first one made
func TestTagImages_WhenTheTagHasStarted_BuildsNothing(t *testing.T) {
	ctx := context.Background()
	tag := filepath.Join(t.TempDir(), "tag")
	require.NoError(t, os.MkdirAll(tag, 0o755))
	built, builds := map[string]string{"sfdouble": "sha256:d", "tools": "sha256:t"}, 0
	build := func(context.Context) (map[string]string, error) { builds++; return built, nil }
	var looked []string
	has := func(_ context.Context, id string) error { looked = append(looked, id); return nil }

	got, err := TagImages(ctx, tag, build, has)
	require.NoError(t, err)
	assert.Equal(t, built, got)
	assert.Equal(t, 1, builds)
	require.NoError(t, RecordStart(tag, Grid{N: 1}, Start{Images: got}))

	got, err = TagImages(ctx, tag, build, has)
	require.NoError(t, err)
	assert.Equal(t, built, got)
	assert.Equal(t, 1, builds)
	assert.ElementsMatch(t, []string{"sha256:d", "sha256:t"}, looked)

	_, err = TagImages(ctx, tag, build, func(_ context.Context, id string) error {
		if id == "sha256:t" {
			return nemesis.ErrImageGone
		}
		return nil
	})
	require.ErrorIs(t, err, nemesis.ErrImageGone)
	require.ErrorContains(t, err, "tools sha256:t")
	assert.Equal(t, 1, builds)
}

// a canary void after the adapter cells were seen would be too late
func TestExecute_WhenACanaryCellIsIncomplete_StartsNoAdapterCell(t *testing.T) {
	r, f := runner(t, []Cell{cellOf("langgraph", "none"), cellOf("canary-perfect", "none"), cellOf("canary-give-up", "none")}, 1)
	broken := errors.New("no docker")
	f.fail = map[string]error{"canary-perfect": broken}

	err := r.Execute(context.Background())

	require.ErrorIs(t, err, ErrCanaryIncomplete)
	require.ErrorIs(t, err, broken)
	require.ErrorContains(t, err, "canary-perfect none charge")
	// every canary cell is tried, no other
	assert.Equal(t, []string{"canary-perfect none 0", "canary-give-up none 0"}, f.calls)

	f.fail, f.calls = nil, nil
	require.NoError(t, r.Execute(context.Background()))
	assert.Equal(t, []string{"canary-perfect none 0", "langgraph none 0"}, f.calls)
}

func TestExecute_WhenARecordedRunWasDeleted_Refuses(t *testing.T) {
	cell := cellOf("langgraph", "none")
	r, f := runner(t, []Cell{cell}, 2)
	require.NoError(t, r.Execute(context.Background()))
	require.NoError(t, r.Execute(context.Background())) // records what is there
	require.NoError(t, os.RemoveAll(runDir(f.tag, cell, 1)))
	f.calls = nil

	err := r.Execute(context.Background())

	require.ErrorIs(t, err, ErrRunGone)
	require.ErrorContains(t, err, cell.RunName(1))
	assert.Empty(t, f.calls)
}

// planned and never started is made later, set aside is accounted for
func TestExecute_WhenARunWasNeverStartedOrWasSetAside_MakesIt(t *testing.T) {
	cell := cellOf("langgraph", "none")
	r, f := runner(t, []Cell{cell}, 2)
	require.NoError(t, RecordRuns(f.tag, []string{cell.RunName(0), cell.RunName(1)}))
	writeRunDir(t, runDir(f.tag, cell, 0), "", false)
	require.NoError(t, r.Made(cell.RunName(0)))

	require.NoError(t, r.Execute(context.Background()))

	assert.Equal(t, []string{"langgraph none 0,1"}, f.calls)
	require.NoError(t, r.Execute(context.Background()))

	// stopped between setting a run aside and making it again
	require.NoError(t, os.RemoveAll(AbortedDir(f.tag)))
	require.NoError(t, os.MkdirAll(AbortedDir(f.tag), 0o755))
	require.NoError(t, os.Rename(runDir(f.tag, cell, 1), filepath.Join(AbortedDir(f.tag), cell.RunName(1)+".1")))
	f.calls = nil
	require.NoError(t, r.Execute(context.Background()))
	assert.Equal(t, []string{"langgraph none 1"}, f.calls)
}

// the run is recorded while the cell is made, so a delete before a restart shows
func TestMade_WhenCalledFromEverySlot_KeepsEveryRun(t *testing.T) {
	r, f := runner(t, nil, 1)
	var names []string
	var wg sync.WaitGroup
	for i := range 16 {
		name := "run-" + strconv.Itoa(i)
		names = append(names, name)
		wg.Go(func() { assert.NoError(t, r.Made(name)) })
	}
	wg.Wait()

	m, _, err := ReadManifest(f.tag)
	require.NoError(t, err)
	assert.ElementsMatch(t, names, m.Made)
}

func TestReadManifest_WhenEmptyOrCutShort_NamesTheFile(t *testing.T) {
	tag := t.TempDir()
	path := filepath.Join(tag, ManifestFile)
	for _, body := range []string{"", `{"n": 20, "starts": [`} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

		_, _, err := ReadManifest(tag)

		require.ErrorIs(t, err, ErrBadManifest, "%q", body)
		require.ErrorContains(t, err, path)
	}
}

func TestExecute_WhenStopped_ReturnsAndMakesNoMore(t *testing.T) {
	r, f := runner(t, []Cell{cellOf("temporal", "none"), cellOf("claude", "none")}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	inner := r.Run
	r.Run = func(c context.Context, cell Cell, indices []int) error {
		cancel()
		return inner(c, cell, indices)
	}

	require.ErrorIs(t, r.Execute(ctx), context.Canceled)
	assert.Len(t, f.calls, 1)
}

// a repository on the real git, with PREREGISTRATION committed
func repo(t *testing.T) (dir string, git Git) {
	t.Helper()
	dir = t.TempDir()
	git = func(ctx context.Context, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.Output()
		return string(out), err
	}
	_, err := git(context.Background(), "init", "-q")
	require.NoError(t, err)
	commit(t, dir, git, "code.go", "1")
	return dir, git
}

func commit(t *testing.T, dir string, git Git, name, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	_, err := git(context.Background(), "add", "-A")
	require.NoError(t, err)
	_, err = git(context.Background(), "commit", "-q", "-m", name)
	require.NoError(t, err)
}

func TestPreregTagFor_WhenTheResultsTagHasANumber_TakesTheSame(t *testing.T) {
	for tag, want := range map[string]string{"baseline-v1": "prereg-v1", "baseline-v2": "prereg-v2", "baseline-v12": "prereg-v12", "smoke": "prereg-v1"} {
		assert.Equal(t, want, PreregTagFor(tag), tag)
	}
}

// nothing but results may differ from what was tagged
func TestCheckTree_WhenACommitFollowsTheTag_AllowsResultsOnly(t *testing.T) {
	const doc = "n: 20\n- guess: a | f | e | OK | w\n"
	for name, tt := range map[string]struct {
		file, body string
		want       error
	}{
		"N":       {"PREREGISTRATION.md", "n: 21\n- guess: a | f | e | OK | w\n", ErrNotPrereg},
		"a guess": {"PREREGISTRATION.md", "n: 20\n- guess: a | f | e | LOST | w\n", ErrNotPrereg},
		"code":    {"code.go", "2", ErrNotPrereg},
		"results": {"results/baseline-v1/run/history.jsonl", "x", nil},
	} {
		ctx := context.Background()
		dir, git := repo(t)
		commit(t, dir, git, "PREREGISTRATION.md", doc)
		_, err := git(ctx, "tag", "prereg-v1")
		require.NoError(t, err)
		commit(t, dir, git, tt.file, tt.body)

		_, err = CheckTree(ctx, git, "prereg-v1", nil)

		require.ErrorIs(t, err, tt.want, name)
	}
}

func TestCheckTree_WhenTheTreeIsNotTheTaggedOne_Refuses(t *testing.T) {
	ctx := context.Background()
	dir, git := repo(t)
	results := []string{"results/baseline-v1", "results/baseline-v1.aborted"}

	_, err := CheckTree(ctx, git, "prereg-v1", results)
	require.ErrorIs(t, err, ErrNoPrereg)

	_, err = git(ctx, "tag", "prereg-v1")
	require.NoError(t, err)
	head, err := git(ctx, "rev-parse", "HEAD")
	require.NoError(t, err)
	got, err := CheckTree(ctx, git, "prereg-v1", results)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(head), got)
	// a second matrix needs its own tag
	_, err = CheckTree(ctx, git, "prereg-v2", results)
	require.ErrorIs(t, err, ErrNoPrereg)

	// the tag's own results do not dirty the tree, or no restart could pass
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "results/baseline-v1/run"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "results/baseline-v1/run/history.jsonl"), nil, 0o600))
	_, err = CheckTree(ctx, git, "prereg-v1", results)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.go"), nil, 0o600))
	_, err = CheckTree(ctx, git, "prereg-v1", results)
	require.ErrorIs(t, err, ErrDirty)
	require.ErrorContains(t, err, "new.go")
	require.NoError(t, os.Remove(filepath.Join(dir, "new.go")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "code.go"), []byte("2"), 0o600))
	_, err = CheckTree(ctx, git, "prereg-v1", results)
	require.ErrorIs(t, err, ErrDirty)

	// a tag on another line of history
	_, err = git(ctx, "checkout", "-q", "--", "code.go")
	require.NoError(t, err)
	_, err = git(ctx, "checkout", "-q", "--orphan", "other")
	require.NoError(t, err)
	commit(t, dir, git, "code.go", "3")
	_, err = CheckTree(ctx, git, "prereg-v1", results)
	require.ErrorIs(t, err, ErrNotAncestor)
}

// results may be committed between two stops, code may not change
func TestSameCode_WhenOnlyResultsWereCommitted_Passes(t *testing.T) {
	ctx := context.Background()
	dir, git := repo(t)
	first, err := git(ctx, "rev-parse", "HEAD")
	require.NoError(t, err)
	commit(t, dir, git, "results/baseline-v1/x", "1")

	require.NoError(t, SameCode(ctx, git, strings.TrimSpace(first)))

	commit(t, dir, git, "code.go", "2")
	require.ErrorIs(t, SameCode(ctx, git, strings.TrimSpace(first)), ErrCodeChanged)
}

func TestManifest_WhenStartedAgain_KeepsTheStartsAndRefusesAnotherGrid(t *testing.T) {
	tag := filepath.Join(t.TempDir(), "tag")
	require.NoError(t, os.MkdirAll(tag, 0o755))
	grid := Grid{N: 2, Columns: []string{"a"}, Faults: []string{"f"}, Effects: []string{"e"}}
	start := Start{Commit: "c1", Clean: true, Images: map[string]string{"tools": "sha256:1"}}

	_, ok, err := ReadManifest(tag)
	require.NoError(t, err)
	assert.False(t, ok)

	require.NoError(t, RecordStart(tag, grid, start))
	require.NoError(t, RecordStart(tag, grid, Start{Commit: "c1", Status: " M x"}))

	got, ok, err := ReadManifest(tag)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, grid, got.Grid)
	assert.Equal(t, []Start{start, {Commit: "c1", Status: " M x"}}, got.Starts)

	other := grid
	other.N = 3
	require.ErrorIs(t, RecordStart(tag, other, start), ErrOtherGrid)
}

func indexList(indices []int) string {
	var out []string
	for _, i := range indices {
		out = append(out, strconv.Itoa(i))
	}
	return strings.Join(out, ",")
}
