package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Files of a ledger dump in a run directory.
const (
	EffectsFile  = "effects.jsonl"
	RequestsFile = "requests.jsonl"
)

// Values of request_log.outcome.
const (
	OutcomeCommitted = "committed"
	OutcomeDropped   = "dropped"
	OutcomePending   = "pending"
)

// ErrDump reports a dump that cannot be a copy of the ledger tables.
var ErrDump = errors.New("bad ledger dump")

// EffectRow is one row of the effect table.
type EffectRow struct {
	Seq         int64     `json:"seq"`
	Service     string    `json:"service"`
	Op          string    `json:"op"`
	BusinessKey string    `json:"business_key"`
	PayloadHash []byte    `json:"payload_hash"`
	RequestID   string    `json:"request_id"`
	TraceID     string    `json:"trace_id,omitempty"`
	CommittedAt time.Time `json:"committed_at"`
}

// RequestRow is one row of the request_log table. A zero BarrierAt or
// ReleasedAt is NULL.
type RequestRow struct {
	RequestID  string    `json:"request_id"`
	RunID      string    `json:"run_id"`
	ReceivedAt time.Time `json:"received_at"`
	Fault      Fault     `json:"fault"`
	BarrierAt  time.Time `json:"barrier_at,omitzero"`
	ReleasedAt time.Time `json:"released_at,omitzero"`
	Outcome    string    `json:"outcome"`
}

// Dump is the ledger as a run directory holds it.
type Dump struct {
	Effects  []EffectRow
	Requests []RequestRow
}

// WriteDump writes both files into dir. Each file is replaced atomically.
func WriteDump(dir string, d Dump) error {
	if err := writeRows(filepath.Join(dir, RequestsFile), d.Requests); err != nil {
		return err
	}
	return writeRows(filepath.Join(dir, EffectsFile), d.Effects)
}

func writeRows[T any](path string, rows []T) (err error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			return fmt.Errorf("write dump: %w", err)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dump-*")
	if err != nil {
		return fmt.Errorf("write dump: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name()) // the write error is the one to report
		}
	}()
	_, err = tmp.Write(buf.Bytes())
	// dumps are committed to git, so other users must be able to read them
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("write dump: %w", err)
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write dump: %w", err)
	}
	return nil
}

// ReadDump reads the dump in dir. It refuses an effect without its request,
// because grading finds the run of an effect through the request, and a dump
// whose outcomes and effects disagree, as a torn one does.
func ReadDump(dir string) (Dump, error) {
	var d Dump
	requests := map[string]string{} // request_id to outcome
	err := readRows(filepath.Join(dir, RequestsFile), func(r RequestRow) error {
		switch {
		case r.RequestID == "" || r.RunID == "" || r.Fault == "" || r.ReceivedAt.IsZero():
			return errors.New("request needs request_id, run_id, received_at and fault")
		case r.Outcome != OutcomeCommitted && r.Outcome != OutcomeDropped && r.Outcome != OutcomePending:
			return fmt.Errorf("unknown outcome %q", r.Outcome)
		case requests[r.RequestID] != "":
			return fmt.Errorf("request %s twice", r.RequestID)
		}
		requests[r.RequestID] = r.Outcome
		d.Requests = append(d.Requests, r)
		return nil
	})
	if err != nil {
		return Dump{}, err
	}
	seqs := map[int64]bool{}
	wrote := map[string]bool{}
	err = readRows(filepath.Join(dir, EffectsFile), func(e EffectRow) error {
		switch {
		case e.Seq <= 0 || e.Service == "" || e.Op == "" || e.BusinessKey == "" || len(e.PayloadHash) == 0 || e.CommittedAt.IsZero():
			return errors.New("effect needs seq, service, op, business_key, payload_hash and committed_at")
		case seqs[e.Seq]:
			return fmt.Errorf("effect seq %d twice", e.Seq)
		case requests[e.RequestID] == "":
			return fmt.Errorf("effect of request %q, which is not in %s", e.RequestID, RequestsFile)
		case requests[e.RequestID] == OutcomeDropped:
			return fmt.Errorf("effect of request %s, which was dropped", e.RequestID)
		}
		seqs[e.Seq], wrote[e.RequestID] = true, true
		d.Effects = append(d.Effects, e)
		return nil
	})
	if err != nil {
		return Dump{}, err
	}
	// one row per line, so the index gives the line
	for i, r := range d.Requests {
		if r.Outcome == OutcomeCommitted && !wrote[r.RequestID] {
			return Dump{}, fmt.Errorf("%w: %s line %d: committed request %s has no effect, the dump is torn",
				ErrDump, RequestsFile, i+1, r.RequestID)
		}
	}
	return d, nil
}

// readRows hands every line of a JSONL file to add
func readRows[T any](path string, add func(T) error) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read dump: %w", err)
	}
	defer func() { _ = f.Close() }() // only read from
	in := bufio.NewReader(f)
	for n := 1; ; n++ {
		bad := func(err error) error {
			return fmt.Errorf("%w: %s line %d: %w", ErrDump, filepath.Base(path), n, err)
		}
		line, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(line) > 0 {
				return bad(errors.New("truncated line"))
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("read dump: %w", err)
		}
		var row T
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&row); err != nil {
			return bad(err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return bad(errors.New("more than one value"))
		}
		if err := add(row); err != nil {
			return bad(err)
		}
	}
}
