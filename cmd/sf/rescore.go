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
	"strings"
)

// matrixFile is the graded summary of a tag, next to its run directories
const matrixFile = "matrix.jsonl"

var errNoRuns = errors.New("no run directories")

// rescore grades every run directory of a tag and rewrites its matrix. It
// writes nothing unless every run can be graded, so that none drops out, and
// reports all that cannot.
func rescore(args []string, out io.Writer, g grader) error {
	tag, tasksDir, err := parse(args, g)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(tag)
	if err != nil {
		return fmt.Errorf("rescore: %w", err)
	}
	runs := map[string]record{}
	var failures []error
	total := 0
	for _, entry := range entries {
		runDir := filepath.Join(tag, entry.Name())
		// Stat follows a symlink, so that a linked run is not left out
		info, err := os.Stat(runDir)
		if err == nil && !info.IsDir() {
			continue
		}
		total++
		if err != nil {
			failures = append(failures, err)
			continue
		}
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
		return fmt.Errorf("%d of %d run directories refused or failed, %s not written:\n%w",
			len(failures), total, matrixFile, errors.Join(failures...))
	}
	if len(runs) == 0 {
		return fmt.Errorf("%s: %w", tag, errNoRuns)
	}
	path := filepath.Join(tag, matrixFile)
	previous, err := readMatrix(path)
	if err != nil {
		return err
	}

	var matrix, report bytes.Buffer
	enc := json.NewEncoder(&matrix)
	var added, changed []string
	for _, id := range slices.Sorted(maps.Keys(runs)) {
		r := runs[id]
		if err := enc.Encode(r); err != nil {
			return fmt.Errorf("write matrix: %w", err)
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
		return fmt.Errorf("write matrix: %w", err)
	}
	_, err = out.Write(report.Bytes())
	return err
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
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read matrix: %w", err)
	}
	records := map[string]record{}
	n := 0
	for line := range strings.Lines(string(body)) {
		n++
		r, err := decodeRecord(line)
		if err == nil && r.RunID == "" {
			err = errors.New("no run_id")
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
func decodeRecord(line string) (record, error) {
	var r record
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return record{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return record{}, errors.New("more than one value")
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
