package history_test

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// the caps, spelled out so that a changed one shows
const (
	lineCap = 65536
	fileCap = 16777216
)

// jsonLine is e as a line of exactly size bytes, the newline included, padded
// through the string that pad points at
func jsonLine(t *testing.T, e *history.Event, pad *string, size int) string {
	t.Helper()
	*pad = "x"
	short, err := json.Marshal(e)
	require.NoError(t, err)
	*pad = strings.Repeat("x", size-len(short))
	long, err := json.Marshal(e)
	require.NoError(t, err)
	require.Len(t, long, size-1)
	return string(long) + "\n"
}

func event(typ history.Type, seq uint64) history.Event {
	return history.Event{Type: typ, RunID: "r1", Seq: seq, Actor: "harness", Time: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
}

func runStartLine(t *testing.T) string {
	t.Helper()
	e := event(history.RunStart, 1)
	e.Task, e.TaskHash, e.Fault = "charge-once", "abc", "none"
	body, err := json.Marshal(e)
	require.NoError(t, err)
	return string(body) + "\n"
}

// historyOfSize is a good history of exactly size bytes, no line over the cap
func historyOfSize(t *testing.T, size int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(runStartLine(t))
	seq := uint64(2)
	for size-b.Len() > lineCap {
		e := event(history.BarrierReached, seq)
		// half lines leave room for a last line of at least half a line
		b.WriteString(jsonLine(t, &e, &e.RequestID, lineCap/2))
		seq++
	}
	end := event(history.RunEnd, seq)
	b.WriteString(jsonLine(t, &end, &end.Error, size-b.Len()))
	return b.String()
}

func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), history.File)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestReadFile_WhenTheFileIsNotARegularFile_Refuses(t *testing.T) {
	good := writeFile(t, historyOfSize(t, 1000))
	link := filepath.Join(t.TempDir(), history.File)
	require.NoError(t, os.Symlink(good, link))
	fifo := filepath.Join(t.TempDir(), history.File)
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	for name, path := range map[string]string{"symlink": link, "device": os.DevNull, "directory": t.TempDir(), "fifo": fifo} {
		t.Run(name, func(t *testing.T) {
			events, err := history.ReadFile(path)

			require.ErrorIs(t, err, ledger.ErrNotRegular)
			assert.Empty(t, events)
		})
	}
}

func TestReadFile_WhenTheSizeIsAtOrOverACap(t *testing.T) {
	longLine := func(size int) string {
		end := event(history.RunEnd, 2)
		return runStartLine(t) + jsonLine(t, &end, &end.Error, size)
	}
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"line at the cap", longLine(lineCap), nil},
		{"line one over the cap", longLine(lineCap + 1), ledger.ErrLineTooLong},
		{"file at the cap", historyOfSize(t, fileCap), nil},
		{"file one over the cap", historyOfSize(t, fileCap+1), ledger.ErrFileTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, err := history.ReadFile(writeFile(t, tc.body))

			if tc.want == nil {
				require.NoError(t, err)
				assert.Len(t, events, strings.Count(tc.body, "\n"))
				return
			}
			require.ErrorIs(t, err, tc.want)
			assert.Empty(t, events)
		})
	}
}

// zeros has no newline, as /dev/zero, but ends so that a broken cap cannot
// exhaust the memory of the test
type zeros struct{ read int }

func (z *zeros) Read(p []byte) (int, error) {
	if z.read >= 2*fileCap {
		return 0, io.EOF
	}
	clear(p)
	z.read += len(p)
	return len(p), nil
}

func TestRead_WhenTheStreamGoesOn_StopsAtTheCap(t *testing.T) {
	z := &zeros{}

	_, err := history.Read(z)

	require.ErrorIs(t, err, ledger.ErrFileTooLarge)
	assert.Less(t, z.read, fileCap+lineCap, "bytes taken from the stream")
}

func TestWriter_WhenACapWouldBeExceeded_WritesNothing(t *testing.T) {
	var out strings.Builder
	w := history.NewWriter(&out)
	start := event(history.RunStart, 1)
	start.Task, start.TaskHash, start.Fault = "charge-once", "abc", "none"
	require.NoError(t, w.Write(start))
	// an event whose line is size bytes
	sized := func(seq uint64, size int) history.Event {
		e := event(history.BarrierReached, seq)
		jsonLine(t, &e, &e.RequestID, size)
		return e
	}

	before := out.Len()
	require.ErrorIs(t, w.Write(sized(2, lineCap+1)), ledger.ErrLineTooLong)
	assert.Equal(t, before, out.Len())

	seq := uint64(2)
	for fileCap-out.Len() > lineCap {
		require.NoError(t, w.Write(sized(seq, lineCap/2)))
		seq++
	}
	left := fileCap - out.Len()
	require.ErrorIs(t, w.Write(sized(seq, left+1)), ledger.ErrFileTooLarge)
	require.NoError(t, w.Write(sized(seq, left)))
	assert.Equal(t, fileCap, out.Len())
}

func TestRead_WhenAKeyIsRepeatedOrMisspelled_Refuses(t *testing.T) {
	const head = `{"type":"run_start","run_id":"r1","time":"2026-12-01T00:00:00Z","seq":1,"actor":"harness","task":"t","task_hash":"h",`
	for name, tail := range map[string]string{
		"two spellings":    `"fault":"kill_post","FAULT":"none"}`,
		"repeated":         `"fault":"kill_post","fault":"none"}`,
		"only other case":  `"Fault":"none"}`,
		"escaped repeated": `"fault":"kill_post","f\u0061ult":"none"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := history.Read(strings.NewReader(head + tail + "\n"))

			require.ErrorIs(t, err, ledger.ErrKey)
			require.ErrorIs(t, err, history.ErrEvent)
			assert.ErrorContains(t, err, "line 1:")
		})
	}
}

func TestOrder_WhenAPrintedFieldHasAControlCharacter_Refuses(t *testing.T) {
	for name, spoil := range map[string]func(*history.Event){
		"newline in run_id": func(e *history.Event) { e.RunID = "r1\nr2 OK" },
		"escape in run_id":  func(e *history.Event) { e.RunID = "r1\x1b[2K" },
		"delete in run_id":  func(e *history.Event) { e.RunID = "r1\x7f" },
		"C1 in run_id":      func(e *history.Event) { e.RunID = "r1\u009b" },
		"task":              func(e *history.Event) { e.Task = "t\r" },
		"task_hash":         func(e *history.Event) { e.TaskHash = "h\t" },
		"column":            func(e *history.Event) { e.Column = "c\n" },
		"effect":            func(e *history.Event) { e.Effect = "e\n" },
		"arm":               func(e *history.Event) { e.Arm = "a\n" },
		"fault":             func(e *history.Event) { e.Fault = "none\n" },
	} {
		t.Run(name, func(t *testing.T) {
			e := event(history.RunStart, 1)
			e.Task, e.TaskHash, e.Fault = "charge-once", "abc", "none"
			spoil(&e)
			body, err := json.Marshal(e)
			require.NoError(t, err)
			var out strings.Builder

			_, readErr := history.Read(strings.NewReader(string(body) + "\n"))
			writeErr := history.NewWriter(&out).Write(e)

			for _, err := range []error{readErr, writeErr} {
				require.ErrorIs(t, err, history.ErrEvent)
				assert.ErrorContains(t, err, "control character")
			}
			assert.Empty(t, out.String())
		})
	}
}
