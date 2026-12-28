// Package history is the record of one run: the events of plan 6.5 and their
// JSONL file.
package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nordew/semelfactive/internal/ledger"
)

// File is the name of the history file in a run directory.
const File = "history.jsonl"

// Type names an event.
type Type string

// Events of a run.
const (
	RunStart        Type = "run_start"
	FaultArmed      Type = "fault_armed"
	BarrierReached  Type = "barrier_reached"
	FaultApplied    Type = "fault_applied"
	FaultReleased   Type = "fault_released"
	RuntimeExit     Type = "runtime_exit"
	RuntimeResumed  Type = "runtime_resumed"
	RuntimeReported Type = "runtime_reported"
	Quiesced        Type = "quiesced"
	RunEnd          Type = "run_end"
)

// Values of Event.Report.
const (
	ReportSuccess = "success"
	ReportFailure = "failure"
)

// Event is one line of a history. Fields after Actor belong to the types named
// next to them.
type Event struct {
	Type  Type      `json:"type"`
	RunID string    `json:"run_id"`
	Time  time.Time `json:"time"`
	Seq   uint64    `json:"seq"`
	Actor string    `json:"actor"`

	Task string `json:"task,omitempty"` // run_start
	// TaskHash is tasks.Task.Hash of the definition the run was started with.
	TaskHash string `json:"task_hash,omitempty"` // run_start
	Column   string `json:"column,omitempty"`    // run_start
	Effect   string `json:"effect,omitempty"`    // run_start
	Arm      string `json:"arm,omitempty"`       // run_start
	Fault    string `json:"fault,omitempty"`     // run_start, fault_armed

	DelayMS   int64  `json:"delay_ms,omitempty"`   // fault_armed: the double's draw
	RequestID string `json:"request_id,omitempty"` // barrier_reached
	Report    string `json:"report,omitempty"`     // runtime_reported
	// LedgerTime is the ledger database's clock at quiescence, so that it
	// compares with effect.committed_at without clock skew.
	LedgerTime time.Time `json:"ledger_time,omitzero"` // quiesced
	Error      string    `json:"error,omitempty"`      // run_end: harness error
}

// Errors a bad history is reported with, wrapped with its line number.
var (
	ErrEmpty        = errors.New("empty history")
	ErrEvent        = errors.New("bad event")
	ErrUnknownEvent = errors.New("unknown event")
	ErrSequence     = errors.New("sequence does not increase")
	ErrRunID        = errors.New("mixed run ids")
	ErrTruncated    = errors.New("truncated line")
	ErrIncomplete   = errors.New("history does not end with run_end")
)

// order holds what the next event of a history is checked against
type order struct {
	runID    string
	seq      uint64
	quiesced bool
	ended    bool
}

// next returns the state after e, or why e cannot follow
func (o order) next(e Event) (order, error) {
	// rest is left with the fields that e's type does not have
	rest := e
	rest.Type, rest.RunID, rest.Time, rest.Seq, rest.Actor = "", "", time.Time{}, 0, ""
	switch e.Type {
	case RunStart:
		rest.Task, rest.TaskHash, rest.Column, rest.Effect, rest.Arm, rest.Fault = "", "", "", "", "", ""
	case FaultArmed:
		rest.Fault, rest.DelayMS = "", 0
	case BarrierReached:
		rest.RequestID = ""
	case RuntimeReported:
		rest.Report = ""
	case Quiesced:
		rest.LedgerTime = time.Time{}
	case RunEnd:
		rest.Error = ""
	case FaultApplied, FaultReleased, RuntimeExit, RuntimeResumed:
	default:
		return o, fmt.Errorf("%w %q", ErrUnknownEvent, e.Type)
	}
	first := o.seq == 0
	switch {
	case e.RunID == "" || e.Actor == "" || e.Time.IsZero():
		return o, fmt.Errorf("%w: %s needs run_id, time and actor", ErrEvent, e.Type)
	// the fields that sf prints or copies into a matrix
	case ledger.HasControl(e.RunID, e.Task, e.TaskHash, e.Column, e.Effect, e.Arm, e.Fault):
		return o, fmt.Errorf("%w: %s has a control character", ErrEvent, e.Type)
	// the fields a text, uuid or timestamptz column could not hold as written
	case ledger.HasNUL(e.Actor, e.Error):
		return o, fmt.Errorf("%w: %s has a NUL", ErrEvent, e.Type)
	case e.RequestID != "" && !ledger.IsUUID(e.RequestID):
		return o, fmt.Errorf("%w: request_id %q is not a lowercase uuid", ErrEvent, e.RequestID)
	case !e.Time.Equal(ledger.Microsecond(e.Time)) || !e.LedgerTime.Equal(ledger.Microsecond(e.LedgerTime)):
		return o, fmt.Errorf("%w: %s has a time finer than a microsecond", ErrEvent, e.Type)
	case !first && e.RunID != o.runID:
		return o, fmt.Errorf("%w: %q after %q", ErrRunID, e.RunID, o.runID)
	case first && e.Type != RunStart:
		return o, fmt.Errorf("%w: %s must be the first event", ErrEvent, RunStart)
	// no gap, so that a lost line shows
	case e.Seq != o.seq+1:
		return o, fmt.Errorf("%w by one: %d after %d", ErrSequence, e.Seq, o.seq)
	case !first && e.Type == RunStart:
		return o, fmt.Errorf("%w: %s comes once", ErrEvent, RunStart)
	case o.ended:
		return o, fmt.Errorf("%w: %s after %s", ErrEvent, e.Type, RunEnd)
	case rest != Event{}:
		return o, fmt.Errorf("%w: %s has a field of another event type", ErrEvent, e.Type)
	case e.Type == RunStart && (e.Task == "" || e.TaskHash == "" || e.Fault == ""):
		return o, fmt.Errorf("%w: %s needs task, task_hash and fault", ErrEvent, RunStart)
	case e.Type == FaultArmed && e.Fault == "":
		return o, fmt.Errorf("%w: %s needs fault", ErrEvent, FaultArmed)
	case e.Type == RuntimeReported && e.Report != ReportSuccess && e.Report != ReportFailure:
		return o, fmt.Errorf("%w: report must be %s or %s", ErrEvent, ReportSuccess, ReportFailure)
	case e.Type == Quiesced && (o.quiesced || e.LedgerTime.IsZero()):
		return o, fmt.Errorf("%w: %s comes once and needs ledger_time", ErrEvent, Quiesced)
	}
	return order{
		runID: e.RunID, seq: e.Seq,
		quiesced: o.quiesced || e.Type == Quiesced,
		ended:    e.Type == RunEnd,
	}, nil
}

// complete reports whether nothing is missing at the end
func (o order) complete() error {
	if !o.ended {
		return ErrIncomplete
	}
	return nil
}

// Read reads a whole history. It returns no events when any line is bad.
func Read(r io.Reader) ([]Event, error) {
	body, err := ledger.ReadCapped(r, ledger.MaxFileBytes, ledger.MaxLineBytes)
	if err != nil {
		return nil, err
	}
	var events []Event
	var state order
	n := 0
	for line := range bytes.Lines(body) {
		n++
		if !bytes.HasSuffix(line, []byte("\n")) {
			return nil, fmt.Errorf("line %d: %w", n, ErrTruncated)
		}
		e, err := decode(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		if state, err = state.next(e); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		events = append(events, e)
	}
	if len(events) == 0 {
		return nil, ErrEmpty
	}
	if err := state.complete(); err != nil {
		return nil, fmt.Errorf("line %d: %w", len(events), err)
	}
	return events, nil
}

// decode reads exactly one object with known fields
func decode(line []byte) (Event, error) {
	var e Event
	if err := ledger.DecodeStrict(line, &e); err != nil {
		return Event{}, fmt.Errorf("%w: %w", ErrEvent, err)
	}
	return e, nil
}

// ReadFile reads the history at path.
func ReadFile(path string) ([]Event, error) {
	f, err := ledger.OpenRegular(path)
	if err != nil {
		return nil, fmt.Errorf("read history: %w", err)
	}
	defer func() { _ = f.Close() }() // only read from
	events, err := Read(f)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return events, nil
}

// cutMark ends an Error that was cut to fit its line
const cutMark = " [cut]"

// Writer appends events to a history. Write refuses what Read would refuse,
// Close a history that Read would find incomplete.
type Writer struct {
	w     io.Writer
	state order
	size  int
	err   error
}

// NewWriter returns a Writer that starts a new history on w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Write appends one event in a single write, its times cut to the microsecond.
// In Error, a NUL and each byte that is not UTF-8 become U+FFFD: it is the one
// field that is repaired, because a run_end that is refused leaves a run that
// cannot be read, where it should be INVALID. For the same reason an Error too
// long for its line is cut and ends with " [cut]". After a failed write the
// Writer keeps returning that error, so nothing follows a half written line.
func (w *Writer) Write(e Event) error {
	if w.err != nil {
		return w.err
	}
	e.Time, e.LedgerTime = ledger.Microsecond(e.Time), ledger.Microsecond(e.LedgerTime)
	// Map hands a bad byte over as RuneError and writes what comes back
	e.Error = strings.Map(func(r rune) rune {
		if r == 0 {
			return utf8.RuneError
		}
		return r
	}, e.Error)
	state, err := w.state.next(e)
	if err != nil {
		return fmt.Errorf("write event: %w", err)
	}
	line, err := encode(e)
	if err == nil && len(line) > ledger.MaxLineBytes && e.Error != "" {
		line, err = encodeCut(e)
	}
	if err != nil {
		return fmt.Errorf("write event: %w", err)
	}
	switch {
	case len(line) > ledger.MaxLineBytes:
		return fmt.Errorf("write event: %w", ledger.ErrLineTooLong)
	case w.size+len(line) > ledger.MaxFileBytes:
		return fmt.Errorf("write event: %w", ledger.ErrFileTooLarge)
	}
	if _, err := w.w.Write(line); err != nil {
		w.err = fmt.Errorf("write event: %w", err)
		return w.err
	}
	w.state, w.size = state, w.size+len(line)
	return nil
}

// encode is e as a line of the file
func encode(e Event) ([]byte, error) {
	line, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// encodeCut is e as a line with the longest prefix of Error that fits the line
// cap with cutMark after it. When the other fields alone do not fit, the line
// is still over the cap. Error must be valid UTF-8.
func encodeCut(e Event) ([]byte, error) {
	full := e.Error
	prefix := func(n int) ([]byte, error) {
		for !utf8.RuneStart(full[n]) {
			n--
		}
		e.Error = full[:n] + cutMark
		return encode(e)
	}
	// a line grows with its prefix, and is over the cap before Error is that long
	over := sort.Search(min(len(full), ledger.MaxLineBytes), func(n int) bool {
		line, err := prefix(n)
		return err != nil || len(line) > ledger.MaxLineBytes
	})
	return prefix(max(over-1, 0))
}

// Close reports whether the history written so far is complete.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	return w.state.complete()
}
