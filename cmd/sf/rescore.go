package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// matrixFile is the graded summary of a tag, next to its run directories
const matrixFile = "matrix.jsonl"

var errNoRuns = errors.New("no run directories")

// rescore grades every run directory of a tag and rewrites its matrix and its
// cells.
func rescore(args []string, out io.Writer, g grader) error {
	return rescoreAndWarn(args, out, os.Stderr, g)
}

// rescoreAndWarn names a void cell on warn and does not fail for it: a rescore
// of a tag that holds wrong canary runs succeeds.
func rescoreAndWarn(args []string, out, warn io.Writer, g grader) error {
	tag, tasksDir, err := parse(args, g)
	if err != nil {
		return err
	}
	cells, err := rescoreTag(tag, tasksDir, out, g)
	if err != nil {
		return err
	}
	if void := voidCells(cells); void != nil {
		if _, err := fmt.Fprintln(warn, "sf: warning:", void); err != nil {
			return err
		}
	}
	return nil
}

// rescoreTag writes nothing unless every run can be graded, so that none drops
// out, and reports all that cannot. It returns the cells it wrote.
func rescoreTag(tag, tasksDir string, out io.Writer, g grader) ([]nemesis.Cell, error) {
	// a trailing separator would make Lstat follow the link
	tag = filepath.Clean(tag)
	info, err := os.Lstat(tag)
	if err != nil {
		return nil, fmt.Errorf("rescore: %w", err)
	}
	// the matrix would be written wherever the link points
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: %w", tag, errTagLink)
	}
	entries, err := os.ReadDir(tag)
	if err != nil {
		return nil, fmt.Errorf("rescore: %w", err)
	}
	runs := map[string]record{}
	var failures []error
	total := 0
	for _, entry := range entries {
		runDir := filepath.Join(tag, entry.Name())
		// A linked run reads from outside the tree. It fails instead of being
		// skipped, so that it does not drop out unnoticed. readMatrix answers
		// for a linked matrix.
		if entry.Type()&os.ModeSymlink != 0 && entry.Name() != matrixFile {
			total++
			failures = append(failures, fmt.Errorf("%s: %w", runDir, errRunLink))
			continue
		}
		if !entry.IsDir() {
			continue
		}
		total++
		r, err := gradeRun(runDir, tasksDir, g)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if _, ok := runs[r.RunID]; ok {
			failures = append(failures, fmt.Errorf("%s: run %q twice", runDir, r.RunID))
			continue
		}
		runs[r.RunID] = r
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("%d of %d run directories refused or failed, %s not written:\n%w",
			len(failures), total, matrixFile, errors.Join(failures...))
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("%s: %w", tag, errNoRuns)
	}
	path := filepath.Join(tag, matrixFile)
	previous, err := readMatrix(path)
	if err != nil {
		return nil, err
	}

	var matrix, report bytes.Buffer
	enc := json.NewEncoder(&matrix)
	var added, changed []string
	for _, id := range slices.Sorted(maps.Keys(runs)) {
		r := runs[id]
		if err := enc.Encode(r); err != nil {
			return nil, fmt.Errorf("write matrix: %w", err)
		}
		fmt.Fprintln(&report, id, r.result())
		old, ok := previous[id]
		switch {
		case !ok:
			added = append(added, fmt.Sprintf("added %s: %s", id, r.result()))
		case old.result() != r.result():
			changed = append(changed, fmt.Sprintf("changed %s: %s -> %s", id, old.result(), r.result()))
		case !same(old, r):
			changed = append(changed, fmt.Sprintf("changed %s: run metadata", id))
		}
	}
	var removed []string
	for _, id := range slices.Sorted(maps.Keys(previous)) {
		if _, ok := runs[id]; !ok {
			removed = append(removed, fmt.Sprintf("removed %s: %s", id, previous[id].result()))
		}
	}
	for _, line := range slices.Concat(changed, added, removed) {
		fmt.Fprintln(&report, line)
	}
	fmt.Fprintf(&report, "%d runs, %d changed, %d added, %d removed\n", len(runs), len(changed), len(added), len(removed))

	if err := replace(path, matrix.Bytes()); err != nil {
		return nil, fmt.Errorf("write matrix: %w", err)
	}
	cells, err := writeCells(tag, slices.Collect(maps.Values(runs)))
	if err != nil {
		return nil, err
	}
	_, err = out.Write(report.Bytes())
	return cells, err
}

// voidCells names every canary cell that is not as fixed
func voidCells(cells []nemesis.Cell) error {
	var void []error
	for _, c := range cells {
		if c.Void {
			void = append(void, fmt.Errorf("%w: %s: expected %s", errVoid, cellName(c), c.Expected))
		}
	}
	return errors.Join(void...)
}

func cellName(c nemesis.Cell) string {
	return fmt.Sprintf("%s %s %s %s", c.Column, c.Fault, c.Effect, c.Arm)
}

// writeCells summarizes the graded runs of a tag into its cells file
func writeCells(tag string, runs []record) ([]nemesis.Cell, error) {
	records := make([]nemesis.Record, 0, len(runs))
	for _, r := range runs {
		records = append(records, nemesis.Record{
			Column: r.Column, Task: r.Task, Fault: r.Fault, Effect: r.Effect, Arm: r.Arm, Verdict: r.Verdict,
		})
	}
	cells := nemesis.Summarize(records)
	var lines bytes.Buffer
	enc := json.NewEncoder(&lines)
	for _, c := range cells {
		if err := enc.Encode(c); err != nil {
			return nil, fmt.Errorf("write cells: %w", err)
		}
	}
	if err := replace(filepath.Join(tag, cellsFile), lines.Bytes()); err != nil {
		return nil, fmt.Errorf("write cells: %w", err)
	}
	return cells, nil
}

// same compares what result does not show
func same(a, b record) bool {
	return a.Task == b.Task && a.Column == b.Column && a.Fault == b.Fault && a.Effect == b.Effect && a.Arm == b.Arm
}

// readMatrix reads the previous matrix by run id. A tag without one has none.
// It is read strictly, or a bad line could hide what changed.
func readMatrix(path string) (map[string]record, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read matrix: %w", err)
	}
	// replacing it would turn the link into a file and leave the target stale
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("read %s: %w", path, errMatrixLink)
	}
	f, err := ledger.OpenRegular(path)
	if err != nil {
		return nil, fmt.Errorf("read matrix: %w", err)
	}
	defer func() { _ = f.Close() }() // only read from
	body, err := ledger.ReadCapped(f, ledger.MaxFileBytes, ledger.MaxLineBytes)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	records := map[string]record{}
	n := 0
	for line := range bytes.Lines(body) {
		n++
		r, err := decodeRecord(line)
		if err == nil && r.RunID == "" {
			err = errors.New("no run_id")
		}
		// all of these can reach the report
		if err == nil && ledger.HasControl(append(r.Flags, r.RunID, r.Task, r.Column, r.Fault, r.Effect, r.Arm, r.Verdict)...) {
			err = errors.New("control character")
		}
		if _, ok := records[r.RunID]; err == nil && ok {
			err = fmt.Errorf("run %q twice", r.RunID)
		}
		if err != nil {
			return nil, fmt.Errorf("read %s line %d: %w", path, n, err)
		}
		records[r.RunID] = r
	}
	return records, nil
}

// decodeRecord reads exactly one object with known fields
func decodeRecord(line []byte) (record, error) {
	var r record
	if err := ledger.DecodeStrict(line, &r); err != nil {
		return record{}, err
	}
	return r, nil
}

// replace writes path through a temporary file, so that it is never half written
func replace(path string, body []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".matrix-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name()) // the write error is the one to report
		}
	}()
	_, err = tmp.Write(body)
	// results are committed to git, so other users must be able to read them
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
