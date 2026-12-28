package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

const (
	lineCap = 65536
	fileCap = 16777216
)

// tagWithMatrix is a tag with one run and the given previous matrix
func tagWithMatrix(t *testing.T, matrix string) string {
	t.Helper()
	tag := t.TempDir()
	writeRun(t, tag, "r1", true)
	require.NoError(t, os.WriteFile(filepath.Join(tag, matrixFile), []byte(matrix), 0o600))
	return tag
}

// refusesMatrix runs rescore and checks that the old matrix stopped it
func refusesMatrix(t *testing.T, matrix string) error {
	t.Helper()
	tag := tagWithMatrix(t, matrix)

	out, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tag)

	require.Error(t, err)
	assert.Empty(t, out)
	body, readErr := os.ReadFile(filepath.Join(tag, matrixFile))
	require.NoError(t, readErr)
	assert.Equal(t, matrix, string(body), "the matrix is left alone")
	return err
}

// matrixLine is the record of a run as a line of exactly size bytes
func matrixLine(t *testing.T, id string, size int) string {
	t.Helper()
	r := record{RunID: id, Verdict: "OK", Flags: []string{}}
	short, err := json.Marshal(r)
	require.NoError(t, err)
	r.Column = strings.Repeat("x", size-len(short)-1)
	long, err := json.Marshal(r)
	require.NoError(t, err)
	require.Len(t, long, size-1)
	return string(long) + "\n"
}

func matrixOfSize(t *testing.T, size int) string {
	t.Helper()
	var b strings.Builder
	n := 0
	for ; size-b.Len() > lineCap; n++ {
		b.WriteString(matrixLine(t, fmt.Sprintf("old%d", n), lineCap/2))
	}
	b.WriteString(matrixLine(t, "last", size-b.Len()))
	return b.String()
}

func TestRescore_WhenTheOldMatrixIsOverACap_Refuses(t *testing.T) {
	require.ErrorIs(t, refusesMatrix(t, matrixLine(t, "r1", lineCap+1)), ledger.ErrLineTooLong)
	require.ErrorIs(t, refusesMatrix(t, matrixOfSize(t, fileCap+1)), ledger.ErrFileTooLarge)
}

func TestRescore_WhenTheOldMatrixIsAtACap_ReadsIt(t *testing.T) {
	for name, matrix := range map[string]string{
		"line": matrixLine(t, "r1", lineCap),
		"file": matrixOfSize(t, fileCap),
	} {
		t.Run(name, func(t *testing.T) {
			out, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tagWithMatrix(t, matrix))

			require.NoError(t, err)
			assert.Contains(t, out, "r1 OK\n")
		})
	}
}

func TestRescore_WhenTheOldMatrixIsAFifo_Refuses(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "r1", true)
	require.NoError(t, syscall.Mkfifo(filepath.Join(tag, matrixFile), 0o600))

	_, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, tag)

	require.ErrorIs(t, err, ledger.ErrNotRegular)
}

func TestRescore_WhenTheOldMatrixHasAControlCharacter_Refuses(t *testing.T) {
	good := record{RunID: "gone", Task: "t", Column: "c", Fault: "f", Effect: "e", Arm: "a", Verdict: "OK", Flags: []string{}}
	for name, spoil := range map[string]func(*record){
		"run_id":  func(r *record) { r.RunID = "gone\nr9 OK" },
		"task":    func(r *record) { r.Task = "t\x1b[2K" },
		"column":  func(r *record) { r.Column = "c\n" },
		"fault":   func(r *record) { r.Fault = "f\n" },
		"effect":  func(r *record) { r.Effect = "e\n" },
		"arm":     func(r *record) { r.Arm = "a\n" },
		"verdict": func(r *record) { r.Verdict = "OK\nforged" },
		"flag":    func(r *record) { r.Flags = []string{"x\rforged"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := good
			spoil(&r)
			body, err := json.Marshal(r)
			require.NoError(t, err)

			err = refusesMatrix(t, string(body)+"\n")

			assert.ErrorContains(t, err, "control character")
			assert.ErrorContains(t, err, "line 1:")
		})
	}
}

func TestRescore_WhenTheOldMatrixRepeatsOrMisspellsAKey_Refuses(t *testing.T) {
	for _, matrix := range []string{
		`{"run_id":"r1","verdict":"LOST","verdict":"OK"}`,
		`{"run_id":"r1","verdict":"LOST","VERDICT":"OK"}`,
		`{"Run_id":"r1","verdict":"OK"}`,
	} {
		require.ErrorIs(t, refusesMatrix(t, matrix+"\n"), ledger.ErrKey, matrix)
	}
}

func TestGrade_WhenTheRunIDWouldForgeALine_PrintsNothing(t *testing.T) {
	dir := writeRun(t, t.TempDir(), "r1", true)
	path := filepath.Join(dir, history.File)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	forged := strings.ReplaceAll(string(body), `"run_id":"r1"`, `"run_id":"r1 OK\nr2"`)
	require.NoError(t, os.WriteFile(path, []byte(forged), 0o600))

	out, err := sf((&fixture{}).grade, "grade", "-tasks", tasksDir, dir)

	require.ErrorIs(t, err, history.ErrEvent)
	assert.Empty(t, out)
}

func TestRescore_WhenTheTagIsASymlink_RefusesAndWritesNothing(t *testing.T) {
	outside := t.TempDir()
	writeRun(t, outside, "r1", true)
	link := filepath.Join(t.TempDir(), "tag")
	require.NoError(t, os.Symlink(outside, link))

	// a trailing separator would make Lstat follow the link
	for _, arg := range []string{link, link + "/", link + "/."} {
		out, err := sf((&fixture{}).grade, "rescore", "-tasks", tasksDir, arg)

		require.ErrorIs(t, err, errTagLink, arg)
		assert.Empty(t, out)
		assert.NoFileExists(t, filepath.Join(outside, matrixFile))
	}
}

func TestRescore_WhenARunDirectoryIsASymlink_RefusesIt(t *testing.T) {
	tag := t.TempDir()
	writeRun(t, tag, "r1", true)
	require.NoError(t, os.Symlink(writeRun(t, t.TempDir(), "r2", true), filepath.Join(tag, "r2")))
	f := &fixture{}

	out, err := sf(f.grade, "rescore", "-tasks", tasksDir, tag)

	require.ErrorIs(t, err, errRunLink)
	assert.ErrorContains(t, err, "1 of 2 run directories")
	assert.ErrorContains(t, err, filepath.Join(tag, "r2"))
	assert.Empty(t, out)
	assert.Len(t, f.calls, 1, "the linked run is not graded")
	assert.NoFileExists(t, filepath.Join(tag, matrixFile))
}
