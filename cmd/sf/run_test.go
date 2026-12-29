package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/nordew/semelfactive/internal/checker"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// each case fails before anything is created
func TestRun_WhenTheFlagsCannotBeRun_ReturnsTheSentinel(t *testing.T) {
	good := []string{"run", "--column", "canary-perfect", "--fault", "none", "--effect", "charge", "--arm", "direct", "-n", "1", "--root", "../..", "--results", t.TempDir()}
	tests := []struct {
		name  string
		extra []string // a repeated flag wins
		want  error
	}{
		{name: "gateway arm", extra: []string{"--arm", "gateway"}, want: nemesis.ErrNoGateway},
		{name: "unknown column", extra: []string{"--column", "no-such-column"}, want: errColumn},
		{name: "F8 on a column with no store", extra: []string{"--fault", "store_partition"}, want: nemesis.ErrNotApplicable},
		{name: "G1", extra: []string{"--fault", "gateway_kill"}, want: nemesis.ErrGatewayFault},
		{name: "no runs", extra: []string{"-n", "0"}, want: nemesis.ErrSpec},
		{name: "max bound below zero", extra: []string{"--max-bound", "-1s"}, want: errRunUsage},
		{name: "stray argument", extra: []string{"stray"}, want: errRunUsage},
		{name: "unknown flag", extra: []string{"--retry"}, want: errRunUsage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sf(nil, append(append([]string{}, good...), tt.extra...)...)

			require.ErrorIs(t, err, tt.want)
		})
	}
}

func TestReport_WhenACanaryCellIsAsFixed_WritesTheMatrixAndTheCells(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "a", true)
	writeRun(t, tag, "b", true)
	f := &fixture{verdicts: map[string]checker.Verdict{}}
	var out strings.Builder

	require.NoError(t, report(tag, tasksDir, &out, f.grade))

	assert.Contains(t, out.String(),
		"cell canary-perfect kill_post charge direct: 2 runs, INVALID 0, OK 2 of 2 [0.342, 1.000], DUPLICATE 0 of 2 [0.000, 0.658], LOST 0 of 2 [0.000, 0.658]\n")
	assert.FileExists(t, filepath.Join(tag, matrixFile))
	body, err := os.ReadFile(filepath.Join(tag, cellsFile))
	require.NoError(t, err)
	var cell nemesis.Cell
	require.NoError(t, json.Unmarshal(body, &cell))
	assert.Equal(t, 2, cell.OK.K)
	assert.False(t, cell.Void)
}

func TestReport_WhenACanaryCellIsWrong_NamesItAndRecordsTheVoid(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "a", true)
	writeRun(t, tag, "b", true)
	f := &fixture{verdicts: map[string]checker.Verdict{"b": {Duplicate: true}}}
	var out strings.Builder

	err := report(tag, tasksDir, &out, f.grade)

	require.ErrorIs(t, err, errVoid)
	assert.Contains(t, err.Error(), "canary-perfect kill_post charge direct: expected OK")
	body, err := os.ReadFile(filepath.Join(tag, cellsFile))
	require.NoError(t, err)
	assert.Contains(t, string(body), `"void":true`)
}

func TestReport_WhenARunCannotBeGraded_ReturnsTheRefusalAndWritesNoCells(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "a", true)
	refused := errors.New("refused")
	f := &fixture{err: refused}

	err := report(tag, tasksDir, &strings.Builder{}, f.grade)

	require.ErrorIs(t, err, refused)
	assert.NoFileExists(t, filepath.Join(tag, cellsFile))
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, l.Close())
	return l.Addr().String()
}

func TestHopCommand_WhenServing_IsHealthyUntilItsContextEnds(t *testing.T) {
	defer goleak.VerifyNone(t)
	env := map[string]string{
		"SF_HOP_UPSTREAM": "http://127.0.0.1:1", "SF_HOP_ADDR": freeAddr(t), "SF_HOP_CONTROL_ADDR": freeAddr(t),
	}
	getenv := func(k string) string { return env[k] }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.Error(t, hopCommand(ctx, "health", getenv), "nothing listens yet")
	done := make(chan error, 1)
	go func() { done <- hopCommand(ctx, "serve", getenv) }()

	require.Eventually(t, func() bool { return hopCommand(ctx, "health", getenv) == nil }, 5*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "serve did not return")
	}
}

func TestHopCommand_WhenMisconfigured_Errors(t *testing.T) {
	none := func(string) string { return "" }

	// bounded, so that a command that serves anyway ends and fails here
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	free := func(k string) string {
		if k == "SF_HOP_UPSTREAM" {
			return ""
		}
		return "127.0.0.1:0"
	}

	require.ErrorIs(t, hopCommand(ctx, "serve", free), errHopUsage)
	require.ErrorIs(t, hopCommand(ctx, "nope", none), errHopUsage)
	_, err := sf(nil, "hop")
	require.ErrorIs(t, err, errHopUsage)
}

func readCells(t *testing.T, tag string) []nemesis.Cell {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(tag, cellsFile))
	require.NoError(t, err)
	var cells []nemesis.Cell
	for line := range strings.Lines(string(body)) {
		var c nemesis.Cell
		require.NoError(t, json.Unmarshal([]byte(line), &c))
		cells = append(cells, c)
	}
	return cells
}

// a regraded tag must not keep the cells of the old grading
func TestRescore_WhenARunIsRegraded_RewritesTheCells(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "a", true)
	f := &fixture{verdicts: map[string]checker.Verdict{}}
	_, err := sf(f.grade, "rescore", "-tasks", tasksDir, tag)
	require.NoError(t, err)
	cells := readCells(t, tag)
	require.Len(t, cells, 1)
	assert.Equal(t, 1, cells[0].OK.K)
	assert.False(t, cells[0].Void)

	f.verdicts["a"] = checker.Verdict{Duplicate: true}
	// the exit code of a void tag is not asserted here, the file is
	_, _ = sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	cells = readCells(t, tag)
	require.Len(t, cells, 1)
	assert.Equal(t, 1, cells[0].Duplicate.K)
	assert.Zero(t, cells[0].OK.K)
	assert.True(t, cells[0].Void)
}

func TestHopAddrs_WhenNothingIsSet_ListensOnLoopbackOnly(t *testing.T) {
	data, control := hopAddrs(func(string) string { return "" })
	assert.Equal(t, []string{"127.0.0.1:8090", "127.0.0.1:8091"}, []string{data, control})

	env := map[string]string{"SF_HOP_ADDR": ":8090", "SF_HOP_CONTROL_ADDR": ":8091"}
	data, control = hopAddrs(func(k string) string { return env[k] })
	assert.Equal(t, []string{":8090", ":8091"}, []string{data, control})
}

// rescore still exits 0 on a void tag, so it has to say that it is one
func TestRescore_WhenACanaryCellIsWrong_NamesItInAWarning(t *testing.T) {
	for name, tt := range map[string]struct {
		verdict checker.Verdict
		want    string
	}{
		"as fixed": {want: ""},
		"wrong": {
			verdict: checker.Verdict{Duplicate: true},
			want:    "sf: warning: a canary cell is wrong, the run tag is void: canary-perfect kill_post charge direct: expected OK\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tag := t.TempDir()
			writeRun(t, tag, "a", true)
			f := &fixture{verdicts: map[string]checker.Verdict{"a": tt.verdict}}
			var out, warn strings.Builder

			require.NoError(t, rescoreAndWarn([]string{"-tasks", tasksDir, tag}, &out, &warn, f.grade))

			assert.Equal(t, tt.want, warn.String())
			assert.NotContains(t, out.String(), "void")
		})
	}
}
