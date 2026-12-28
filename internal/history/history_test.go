package history_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
)

const (
	startLine  = `{"type":"run_start","run_id":"r1","time":"2026-12-28T10:00:00Z","seq":1,"actor":"harness","task":"charge-once","task_hash":"h","fault":"none"}`
	secondLine = `{"type":"runtime_exit","run_id":"r1","time":"2026-12-28T10:00:01Z","seq":2,"actor":"nemesis"}`
)

// planEvents is the event list of plan 6.5, in its order
var planEvents = []history.Type{
	"run_start", "fault_armed", "barrier_reached", "fault_applied", "fault_released",
	"runtime_exit", "runtime_resumed", "runtime_reported", "quiesced", "run_end",
}

func fullHistory() []history.Event {
	at := time.Date(2026, 12, 28, 10, 0, 0, 1000, time.UTC)
	events := make([]history.Event, 0, len(planEvents))
	for i, typ := range planEvents {
		e := history.Event{
			Type: typ, RunID: "r1", Time: at.Add(time.Duration(i) * time.Second), Seq: uint64(i + 1), Actor: "harness",
		}
		switch typ {
		case history.RunStart:
			e.Task, e.Column, e.Fault, e.Effect, e.Arm = "charge-once", "canary-perfect", "kill_post", "charge", "direct"
			e.TaskHash = "h"
		case history.FaultArmed:
			e.Fault, e.DelayMS = "kill_post", 1500
		case history.BarrierReached:
			e.RequestID = "00000000-0000-4000-8000-000000000001"
		case history.RuntimeReported:
			e.Report = history.ReportSuccess
		case history.Quiesced:
			e.LedgerTime = at.Add(time.Minute)
		case history.RunEnd:
			e.Error = "boom"
		}
		events = append(events, e)
	}
	return events
}

func TestWriterAndRead_WhenEveryEventOfThePlan_RoundTrips(t *testing.T) {
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	for _, e := range fullHistory() {
		require.NoError(t, w.Write(e))
	}

	got, err := history.Read(bytes.NewReader(buf.Bytes()))

	require.NoError(t, err)
	assert.Equal(t, fullHistory(), got)
	assert.Equal(t, len(planEvents), strings.Count(buf.String(), "\n"), "one line per event")
}

func TestRead_WhenTheFileIsBad_NamesTheLine(t *testing.T) {
	line := func(typ, run string, seq string, extra string) string {
		return `{"type":"` + typ + `","run_id":"` + run + `","time":"2026-12-28T10:00:02Z","seq":` + seq + `,"actor":"harness"` + extra + `}`
	}
	head := startLine + "\n" + secondLine + "\n"
	const start = `,"task":"t","task_hash":"h","fault":"none"`
	// a third line that is fine by itself, with one field its type does not have
	wrongField := func(typ, field string) string { return head + line(typ, "r1", "3", field) + "\n" }
	tests := []struct {
		name string
		in   string
		want error
		at   string
	}{
		{name: "unknown event", in: head + line("teleported", "r1", "3", "") + "\n", want: history.ErrUnknownEvent, at: "line 3:"},
		{name: "repeated sequence", in: head + line("run_end", "r1", "2", "") + "\n", want: history.ErrSequence, at: "line 3:"},
		{name: "sequence goes back", in: head + line("run_end", "r1", "1", "") + "\n", want: history.ErrSequence, at: "line 3:"},
		{name: "mixed run ids", in: head + line("run_end", "r2", "3", "") + "\n", want: history.ErrRunID, at: "line 3:"},
		{name: "empty run id", in: line("run_start", "", "1", start) + "\n", want: history.ErrEvent, at: "line 1:"},
		{name: "no newline at the end", in: head + line("run_end", "r1", "3", ""), want: history.ErrTruncated, at: "line 3:"},
		{name: "cut inside an object", in: head + `{"type":"run_e`, want: history.ErrTruncated, at: "line 3:"},
		{name: "not json", in: head + "nope\n", want: history.ErrEvent, at: "line 3:"},
		{name: "blank line", in: startLine + "\n\n" + secondLine + "\n", want: history.ErrEvent, at: "line 2:"},
		{name: "two objects on a line", in: head + line("run_end", "r1", "3", "") + "{}\n", want: history.ErrEvent, at: "line 3:"},
		{name: "unknown field", in: head + line("run_end", "r1", "3", `,"nope":1`) + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "no actor", in: head + `{"type":"run_end","run_id":"r1","time":"2026-12-28T10:00:02Z","seq":3}` + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "no time", in: head + `{"type":"run_end","run_id":"r1","seq":3,"actor":"harness"}` + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "quiesced without ledger time", in: head + line("quiesced", "r1", "3", "") + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "quiesced twice", in: head + line("quiesced", "r1", "3", `,"ledger_time":"2026-12-28T10:00:02Z"`) + "\n" +
			line("quiesced", "r1", "4", `,"ledger_time":"2026-12-28T10:00:02Z"`) + "\n", want: history.ErrEvent, at: "line 4:"},
		{name: "unknown report", in: head + line("runtime_reported", "r1", "3", `,"report":"maybe"`) + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "does not start with run_start", in: secondLine + "\n", want: history.ErrEvent, at: "line 1:"},
		{name: "run_start twice", in: head + line("run_start", "r1", "3", start) + "\n", want: history.ErrEvent, at: "line 3:"},
		{name: "run_start without task", in: line("run_start", "r1", "1", `,"task_hash":"h","fault":"none"`) + "\n", want: history.ErrEvent, at: "line 1:"},
		{name: "no run_end", in: head, want: history.ErrIncomplete, at: "line 2:"},
		{name: "gap in sequence", in: head + line("run_end", "r1", "4", "") + "\n", want: history.ErrSequence, at: "line 3:"},
		{name: "sequence does not start at 1", in: line("run_start", "r1", "2", start) + "\n", want: history.ErrSequence, at: "line 1:"},
		{name: "event after run_end", in: head + line("run_end", "r1", "3", "") + "\n" + line("runtime_exit", "r1", "4", "") + "\n", want: history.ErrEvent, at: "line 4:"},
		{name: "run_start without fault", in: line("run_start", "r1", "1", `,"task":"t","task_hash":"h"`) + "\n", want: history.ErrEvent, at: "line 1:"},
		{name: "run_start without task hash", in: line("run_start", "r1", "1", `,"task":"t","fault":"none"`) + "\n", want: history.ErrEvent, at: "line 1:"},
		{name: "fault_armed without fault", in: wrongField("fault_armed", ""), want: history.ErrEvent, at: "line 3:"},
		{name: "error outside run_end", in: wrongField("runtime_exit", `,"error":"boom"`), want: history.ErrEvent, at: "line 3:"},
		{name: "report outside runtime_reported", in: wrongField("runtime_exit", `,"report":"success"`), want: history.ErrEvent, at: "line 3:"},
		{name: "ledger time outside quiesced", in: wrongField("runtime_exit", `,"ledger_time":"2026-12-28T10:00:02Z"`), want: history.ErrEvent, at: "line 3:"},
		{name: "task outside run_start", in: wrongField("runtime_exit", `,"task":"t"`), want: history.ErrEvent, at: "line 3:"},
		{name: "task hash outside run_start", in: wrongField("runtime_exit", `,"task_hash":"h"`), want: history.ErrEvent, at: "line 3:"},
		{name: "column outside run_start", in: wrongField("runtime_exit", `,"column":"c"`), want: history.ErrEvent, at: "line 3:"},
		{name: "effect outside run_start", in: wrongField("runtime_exit", `,"effect":"charge"`), want: history.ErrEvent, at: "line 3:"},
		{name: "arm outside run_start", in: wrongField("runtime_exit", `,"arm":"direct"`), want: history.ErrEvent, at: "line 3:"},
		{name: "fault on another event", in: wrongField("runtime_exit", `,"fault":"kill_post"`), want: history.ErrEvent, at: "line 3:"},
		{name: "delay outside fault_armed", in: wrongField("runtime_exit", `,"delay_ms":1`), want: history.ErrEvent, at: "line 3:"},
		{name: "request id outside barrier_reached", in: wrongField("runtime_exit", `,"request_id":"00000000-0000-4000-8000-000000000001"`), want: history.ErrEvent, at: "line 3:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := history.Read(strings.NewReader(tt.in))

			require.ErrorIs(t, err, tt.want)
			assert.True(t, strings.HasPrefix(err.Error(), tt.at), "%q does not start with %q", err, tt.at)
			assert.Nil(t, got)
		})
	}
}

func TestRead_WhenTheFileIsEmpty_ReturnsErrEmpty(t *testing.T) {
	_, err := history.Read(strings.NewReader(""))

	assert.ErrorIs(t, err, history.ErrEmpty)
}

func TestRead_WhenTheReaderFails_ReturnsItsError(t *testing.T) {
	broken := errors.New("disk gone")

	_, err := history.Read(io.MultiReader(strings.NewReader(startLine+"\n"), &failingReader{broken}))

	assert.ErrorIs(t, err, broken)
}

type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestReadFile_WhenTheFileIsMissing_ReturnsNotExist(t *testing.T) {
	_, err := history.ReadFile(filepath.Join(t.TempDir(), history.File))

	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriter_WhenTheEventWouldNotReadBack_WritesNothing(t *testing.T) {
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	events := fullHistory()
	require.NoError(t, w.Write(events[0]))
	before := buf.Len()

	err := w.Write(events[0])

	require.ErrorIs(t, err, history.ErrSequence)
	assert.Equal(t, before, buf.Len())
	assert.NoError(t, w.Write(events[1]), "a refused event must not advance the writer")
}

type shortWriter struct{ calls int }

func (w *shortWriter) Write(p []byte) (int, error) {
	w.calls++
	return len(p) / 2, io.ErrShortWrite
}

func TestWriter_WhenAWriteFails_RefusesLaterEvents(t *testing.T) {
	sink := &shortWriter{}
	w := history.NewWriter(sink)
	events := fullHistory()

	require.ErrorIs(t, w.Write(events[0]), io.ErrShortWrite)

	assert.ErrorIs(t, w.Write(events[1]), io.ErrShortWrite)
	assert.Equal(t, 1, sink.calls, "nothing may follow a half written line")
}

func TestWriterClose_WhenRunEndIsMissing_ReturnsErrIncomplete(t *testing.T) {
	w := history.NewWriter(io.Discard)
	events := fullHistory()
	assert.ErrorIs(t, w.Close(), history.ErrIncomplete, "nothing written")
	for _, e := range events[:len(events)-1] {
		require.NoError(t, w.Write(e))
	}
	require.ErrorIs(t, w.Close(), history.ErrIncomplete)

	require.NoError(t, w.Write(events[len(events)-1]))

	assert.NoError(t, w.Close())
}

func TestWriter_WhenTheEventBreaksTheFormat_RefusesIt(t *testing.T) {
	events := fullHistory()
	gap, wrong, after := events[1], events[1], events[1]
	gap.Seq = 3
	wrong.Type, wrong.Fault, wrong.DelayMS, wrong.Error = history.RuntimeExit, "", 0, "boom"
	after.Seq = uint64(len(events) + 1)
	w := history.NewWriter(io.Discard)
	require.NoError(t, w.Write(events[0]))

	assert.ErrorIs(t, w.Write(gap), history.ErrSequence)
	assert.ErrorIs(t, w.Write(wrong), history.ErrEvent)
	for _, e := range events[1:] {
		require.NoError(t, w.Write(e))
	}
	assert.ErrorIs(t, w.Write(after), history.ErrEvent, "after run_end")
}
