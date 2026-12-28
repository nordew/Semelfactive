package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// fixture is a test-only oracle: it answers by run id and records its calls
type fixture struct {
	verdicts map[string]checker.Verdict
	errs     map[string]error // per run id
	err      error
	calls    []checker.Case
}

func (f *fixture) grade(c checker.Case) (checker.Verdict, error) {
	f.calls = append(f.calls, c)
	id := c.History[0].RunID
	if err := f.errs[id]; err != nil {
		return checker.Verdict{}, err
	}
	return f.verdicts[id], f.err
}

const tasksDir = "../../tasks"

func writeRun(t *testing.T, dir, runID string, quiesced bool) string {
	t.Helper()
	runDir := filepath.Join(dir, runID)
	require.NoError(t, os.MkdirAll(runDir, 0o755))
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	f, err := os.Create(filepath.Join(runDir, history.File))
	require.NoError(t, err)
	w := history.NewWriter(f)
	task, err := tasks.Load(tasksDir, "charge-once")
	require.NoError(t, err)
	require.NoError(t, w.Write(history.Event{
		TaskHash: task.Hash(),
		Type:     history.RunStart, RunID: runID, Time: at, Seq: 1, Actor: "harness",
		Task: "charge-once", Column: "canary-perfect", Fault: "kill_post", Effect: "charge", Arm: "direct",
	}))
	if quiesced {
		require.NoError(t, w.Write(history.Event{
			Type: history.Quiesced, RunID: runID, Time: at, Seq: 2, Actor: "harness", LedgerTime: at,
		}))
	}
	end := uint64(2)
	if quiesced {
		end = 3
	}
	require.NoError(t, w.Write(history.Event{Type: history.RunEnd, RunID: runID, Time: at, Seq: end, Actor: "harness"}))
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	require.NoError(t, ledger.WriteDump(runDir, ledger.Dump{}))
	return runDir
}

func sf(g grader, args ...string) (string, error) {
	var out strings.Builder
	err := dispatch(args, &out, g)
	return out.String(), err
}

func TestGrade_WhenTheRunIsGood_PrintsOneLine(t *testing.T) {
	tests := []struct {
		name    string
		verdict checker.Verdict
		want    string
	}{
		{name: "ok", want: "r1 OK\n"},
		{name: "duplicate", verdict: checker.Verdict{Duplicate: true}, want: "r1 DUPLICATE\n"},
		{name: "lost with overclaim", verdict: checker.Verdict{Lost: true, Overclaim: true}, want: "r1 LOST OVERCLAIM\n"},
		{name: "both", verdict: checker.Verdict{Duplicate: true, Lost: true}, want: "r1 DUPLICATE+LOST\n"},
		{name: "invalid", verdict: checker.Verdict{Invalid: true}, want: "r1 INVALID\n"},
		{name: "ok with underclaim", verdict: checker.Verdict{Underclaim: true}, want: "r1 OK UNDERCLAIM\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runDir := writeRun(t, t.TempDir(), "r1", true)
			f := &fixture{verdicts: map[string]checker.Verdict{"r1": tt.verdict}}

			out, err := sf(f.grade, "grade", "-tasks", tasksDir, runDir)

			require.NoError(t, err)
			assert.Equal(t, tt.want, out)
			require.Len(t, f.calls, 1)
			assert.Equal(t, "charge-once", f.calls[0].Task.Name)
			assert.Equal(t, "order-1001", f.calls[0].Task.Effects[0].BusinessKey)
			assert.Len(t, f.calls[0].History, 3)
			assert.Equal(t, ledger.Dump{}, f.calls[0].Ledger)
		})
	}
}

func TestGrade_WhenTheGraderRefuses_FailsNamingTheRunAndPrintsNothing(t *testing.T) {
	runDir := writeRun(t, t.TempDir(), "r1", false)
	f := &fixture{err: checker.ErrNotQuiesced}

	out, err := sf(f.grade, "grade", "-tasks", tasksDir, runDir)

	require.ErrorIs(t, err, checker.ErrNotQuiesced)
	assert.Contains(t, err.Error(), "run r1 ")
	assert.Len(t, f.calls, 1)
	assert.Empty(t, out)
}

// INVALID comes before refusal, so only the grader may refuse
func TestGrade_WhenTheRunHasNoQuiescedEvent_LeavesTheRulingToTheGrader(t *testing.T) {
	runDir := writeRun(t, t.TempDir(), "r1", false)
	f := &fixture{verdicts: map[string]checker.Verdict{"r1": {Invalid: true}}}

	out, err := sf(f.grade, "grade", "-tasks", tasksDir, runDir)

	require.NoError(t, err)
	assert.Equal(t, "r1 INVALID\n", out)
}

func TestSubcommands_WhenTheTaskFileChangedSinceTheRun_RefuseNamingBothHashes(t *testing.T) {
	tag := t.TempDir()
	runDir := writeRun(t, tag, "r1", true)
	edited := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(edited, "charge-once.json"), []byte(
		`{"name":"charge-once","effects":[{"service":"billing","op":"charge","business_key":"order-1001","expected":2}]}`), 0o600))
	recorded, err := tasks.Load(tasksDir, "charge-once")
	require.NoError(t, err)
	now, err := tasks.Load(edited, "charge-once")
	require.NoError(t, err)
	f := &fixture{}

	for _, args := range [][]string{{"grade", "-tasks", edited, runDir}, {"rescore", "-tasks", edited, tag}} {
		out, err := sf(f.grade, args...)

		require.ErrorIs(t, err, errTaskChanged, args[0])
		for _, want := range []string{"run r1 ", "charge-once", recorded.Hash(), now.Hash()} {
			assert.Contains(t, err.Error(), want, args[0])
		}
		assert.Empty(t, out)
	}
	assert.Empty(t, f.calls)
	assert.NoFileExists(t, filepath.Join(tag, matrixFile))
}

// the harness writes both files even when the ledger was unreachable, so that
// such a run is graded INVALID and does not block the matrix of its tag
func TestGrade_WhenBothDumpFilesAreEmpty_ReachesTheGrader(t *testing.T) {
	tag := t.TempDir()
	runDir := writeRun(t, tag, "r1", false)
	for _, name := range []string{ledger.EffectsFile, ledger.RequestsFile} {
		require.NoError(t, os.WriteFile(filepath.Join(runDir, name), nil, 0o600))
	}
	f := &fixture{verdicts: map[string]checker.Verdict{"r1": {Invalid: true}}}

	for _, args := range [][]string{{"grade", "-tasks", tasksDir, runDir}, {"rescore", "-tasks", tasksDir, tag}} {
		out, err := sf(f.grade, args...)

		require.NoError(t, err, args[0])
		assert.Contains(t, out, "r1 INVALID\n", args[0])
	}
	require.Len(t, f.calls, 2)
	assert.Equal(t, ledger.Dump{}, f.calls[0].Ledger)
}

func TestGrade_WhenAnInputIsMissingOrBad_Fails(t *testing.T) {
	tests := []struct {
		name  string
		spoil func(t *testing.T, runDir string)
		args  []string
		want  string
	}{
		{name: "no history", spoil: remove(history.File), want: history.File},
		{name: "no effects", spoil: remove(ledger.EffectsFile), want: ledger.EffectsFile},
		{name: "no requests", spoil: remove(ledger.RequestsFile), want: ledger.RequestsFile},
		{name: "malformed history", spoil: appendTo(history.File, "nope\n"), want: "line 4:"},
		{name: "truncated history", spoil: appendTo(history.File, `{"type":`), want: "line 4: truncated line"},
		{name: "malformed dump", spoil: appendTo(ledger.EffectsFile, "nope\n"), want: "effects.jsonl line 1:"},
		{name: "unknown task", spoil: func(*testing.T, string) {}, args: []string{"-tasks", "."}, want: "charge-once.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runDir := writeRun(t, t.TempDir(), "r1", true)
			tt.spoil(t, runDir)
			args := tt.args
			if args == nil {
				args = []string{"-tasks", tasksDir}
			}
			f := &fixture{}

			out, err := sf(f.grade, append(append([]string{"grade"}, args...), runDir)...)

			require.ErrorContains(t, err, tt.want)
			assert.Empty(t, f.calls)
			assert.Empty(t, out)
		})
	}
}

func remove(name string) func(*testing.T, string) {
	return func(t *testing.T, runDir string) { require.NoError(t, os.Remove(filepath.Join(runDir, name))) }
}

func appendTo(name, text string) func(*testing.T, string) {
	return func(t *testing.T, runDir string) {
		f, err := os.OpenFile(filepath.Join(runDir, name), os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(text)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
}

func TestSubcommands_WhenTheArgumentsAreWrong_ReturnUsage(t *testing.T) {
	for _, args := range [][]string{
		{"grade"}, {"grade", "a", "b"}, {"grade", "-nope", "a"}, {"grade", ""},
		{"rescore"}, {"rescore", "a", "b"},
	} {
		_, err := sf((&fixture{}).grade, args...)

		assert.ErrorIs(t, err, errUsage, "%q", args)
	}
}

func TestSubcommands_WhenTheOracleFails_ReturnItsError(t *testing.T) {
	tag := t.TempDir()
	runDir := writeRun(t, tag, "r1", true)
	broken := errors.New("oracle broke")
	f := &fixture{err: broken}

	_, err := sf(f.grade, "grade", "-tasks", tasksDir, runDir)
	require.ErrorIs(t, err, broken)

	_, err = sf(f.grade, "rescore", "-tasks", tasksDir, tag)
	require.ErrorIs(t, err, broken)
	assert.NoFileExists(t, filepath.Join(tag, matrixFile))
}

func TestSubcommands_WhenThereIsNoChecker_SaySo(t *testing.T) {
	for _, command := range []string{"grade", "rescore"} {
		_, err := sf(nil, command, t.TempDir())

		assert.ErrorIs(t, err, errNoChecker, command)
	}
}

func line(run, verdict, flags string) string {
	return `{"run_id":"` + run + `","task":"charge-once","column":"canary-perfect","fault":"kill_post",` +
		`"effect":"charge","arm":"direct","verdict":"` + verdict + `","flags":[` + flags + `]}` + "\n"
}

func TestRescore_WhenRunAgain_RewritesTheMatrixAndReportsWhatChanged(t *testing.T) {
	tag := t.TempDir()
	// directory order must not decide the order of the matrix
	writeRun(t, tag, "r2", true)
	writeRun(t, tag, "r1", true)
	require.NoError(t, os.Rename(filepath.Join(tag, "r1"), filepath.Join(tag, "zz")))
	read := func() string {
		body, err := os.ReadFile(filepath.Join(tag, matrixFile))
		require.NoError(t, err)
		return string(body)
	}
	f := &fixture{verdicts: map[string]checker.Verdict{}}

	out, err := sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	require.NoError(t, err)
	assert.Equal(t, "r1 OK\nr2 OK\nadded r1: OK\nadded r2: OK\n2 runs, 0 changed, 2 added, 0 removed\n", out)
	first := line("r1", "OK", "") + line("r2", "OK", "")
	assert.Equal(t, first, read())

	out, err = sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	require.NoError(t, err)
	assert.Equal(t, "r1 OK\nr2 OK\n2 runs, 0 changed, 0 added, 0 removed\n", out)
	assert.Equal(t, first, read())

	f.verdicts["r2"] = checker.Verdict{Duplicate: true, Overclaim: true}
	require.NoError(t, os.RemoveAll(filepath.Join(tag, "zz")))
	writeRun(t, tag, "r3", true)

	out, err = sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	require.NoError(t, err)
	assert.Equal(t, "r2 DUPLICATE OVERCLAIM\nr3 OK\n"+
		"changed r2: OK -> DUPLICATE OVERCLAIM\nadded r3: OK\nremoved r1: OK\n"+
		"2 runs, 1 changed, 1 added, 1 removed\n", out)
	assert.Equal(t, line("r2", "DUPLICATE", `"OVERCLAIM"`)+line("r3", "OK", ""), read())
}

func TestRescore_WhenARunCannotBeGraded_LeavesTheMatrixAlone(t *testing.T) {
	tests := []struct {
		name  string
		spoil func(t *testing.T, tag string)
		want  string
	}{
		{name: "refused", spoil: func(t *testing.T, tag string) { writeRun(t, tag, "refused", false) }, want: "run refused "},
		{name: "empty run directory", spoil: func(t *testing.T, tag string) {
			require.NoError(t, os.Mkdir(filepath.Join(tag, "r2"), 0o755))
		}, want: history.File},
		{name: "same run twice", spoil: func(t *testing.T, tag string) {
			writeRun(t, tag, "r2", true)
			require.NoError(t, os.CopyFS(filepath.Join(tag, "copy"), os.DirFS(filepath.Join(tag, "r2"))))
		}, want: `run "r2" twice`},
		{name: "matrix is not readable", spoil: appendTo(matrixFile, "nope\n"), want: matrixFile + " line 2:"},
		{name: "matrix with a run twice", spoil: appendTo(matrixFile, line("r1", "OK", "")), want: matrixFile + " line 2:"},
		{name: "matrix with an unknown field", spoil: appendTo(matrixFile, `{"run_id":"r9","nope":1}`+"\n"), want: matrixFile + " line 2:"},
		{name: "matrix line without a run id", spoil: appendTo(matrixFile, `{"verdict":"OK"}`+"\n"), want: matrixFile + " line 2:"},
		{name: "matrix with two objects on a line", spoil: appendTo(matrixFile, `{"run_id":"r8"}{"run_id":"r9"}`+"\n"), want: matrixFile + " line 2:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tag := t.TempDir()
			writeRun(t, tag, "r1", true)
			previous := line("r1", "LOST", "")
			require.NoError(t, os.WriteFile(filepath.Join(tag, matrixFile), []byte(previous), 0o600))
			tt.spoil(t, tag)
			before, err := os.ReadFile(filepath.Join(tag, matrixFile))
			require.NoError(t, err)

			f := &fixture{errs: map[string]error{"refused": checker.ErrNotQuiesced}}
			_, err = sf(f.grade, "rescore", "-tasks", tasksDir, tag)

			require.ErrorContains(t, err, tt.want)
			after, err := os.ReadFile(filepath.Join(tag, matrixFile))
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
		})
	}
}

func TestRescore_WhenThereAreNoRuns_Fails(t *testing.T) {
	empty := t.TempDir()
	onlyMatrix := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(onlyMatrix, matrixFile), []byte(line("r1", "OK", "")), 0o600))

	for _, tag := range []string{empty, onlyMatrix} {
		_, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tag)

		assert.ErrorIs(t, err, errNoRuns)
	}
	_, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, filepath.Join(empty, "absent"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	body, err := os.ReadFile(filepath.Join(onlyMatrix, matrixFile))
	require.NoError(t, err)
	assert.Equal(t, line("r1", "OK", ""), string(body))
}

func TestRescore_WhenARunDirectoryIsASymlink_GradesIt(t *testing.T) {
	tag := t.TempDir()
	target := writeRun(t, t.TempDir(), "r1", true)
	require.NoError(t, os.Symlink(target, filepath.Join(tag, "r1")))

	out, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tag)

	require.NoError(t, err)
	assert.Contains(t, out, "r1 OK\n")
}

func TestRescore_WhenSeveralRunsAreRefusedOrFail_ListsEveryOne(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "r1", true)
	writeRun(t, tag, "r2", false)
	require.NoError(t, os.Mkdir(filepath.Join(tag, "r3"), 0o755))
	writeRun(t, tag, "r4", true)
	require.NoError(t, os.Symlink(filepath.Join(tag, "gone"), filepath.Join(tag, "r5")))
	writeRun(t, tag, "r6", true)
	broken := errors.New("oracle broke")
	f := &fixture{errs: map[string]error{"r2": checker.ErrNotQuiesced, "r4": broken}}

	out, err := sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	require.ErrorIs(t, err, checker.ErrNotQuiesced)
	require.ErrorIs(t, err, broken)
	require.ErrorIs(t, err, os.ErrNotExist)
	for _, want := range []string{"4 of 6 run directories", "run r2 ", filepath.Join(tag, "r3"), "run r4 ", filepath.Join(tag, "r5")} {
		assert.Contains(t, err.Error(), want)
	}
	assert.Empty(t, out)
	assert.Len(t, f.calls, 4, "r6 is graded after the failures")
	assert.NoFileExists(t, filepath.Join(tag, matrixFile))
}

func TestRescore_WhenTheMatrixIsASymlink_RefusesAndLeavesIt(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "r1", true)
	target := filepath.Join(t.TempDir(), "elsewhere.jsonl")
	require.NoError(t, os.WriteFile(target, []byte(line("r1", "LOST", "")), 0o600))
	link := filepath.Join(tag, matrixFile)
	require.NoError(t, os.Symlink(target, link))

	out, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tag)

	require.ErrorIs(t, err, errMatrixLink)
	assert.Empty(t, out)
	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, info.Mode().Type())
	body, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, line("r1", "LOST", ""), string(body))
}
