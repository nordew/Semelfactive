package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nordew/semelfactive/internal/baseline"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/nemesis"
)

var (
	errMatrixUsage = errors.New("usage: sf matrix [--root repo] <results/tag>")
	errStale       = errors.New("the matrix does not hold every run, run sf rescore first")
	errIncomplete  = errors.New("cells are missing or short of N")
	errExtra       = errors.New("the tag holds cells that are not in its grid, or more runs than N")
	errNoValid     = errors.New("cells have no valid run")
	errNoManifest  = errors.New("a baseline tag has a manifest, this one has none")
	errMovedTag    = errors.New("the preregistration under the git tag is not the one the runs were started with")
)

// columnFor is a column of the preregistration's header. A name that is none
// gets a column with nothing to declare, which the grid check names.
func columnFor(name string) nemesis.Column {
	column, err := columnByName(nemesis.NewDocker(), name, time.Second)
	if err != nil {
		return nemesis.ContainerColumn{ColumnName: name}
	}
	return column
}

// matrixCommand prints the cells of a tag from what sf rescore wrote. It grades
// nothing.
func matrixCommand(args []string, out io.Writer) error {
	var root string
	flags := flag.NewFlagSet("sf matrix", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&root, "root", ".", "repository root")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w: %w", errMatrixUsage, err)
	}
	if flags.NArg() != 1 || flags.Arg(0) == "" {
		return errMatrixUsage
	}
	tag, err := filepath.Abs(flags.Arg(0))
	if err != nil {
		return err
	}
	manifest, ok, err := baseline.ReadManifest(tag)
	if err != nil {
		return err
	}
	started := ""
	if ok && len(manifest.Starts) > 0 {
		started = manifest.Starts[0].Commit
	}
	prereg, err := preregOf(context.Background(), root, filepath.Base(tag), started)
	if err != nil {
		return err
	}
	grid := prereg.Grid
	switch {
	case baseline.IsBaselineTag(filepath.Base(tag)):
		if started == "" {
			return fmt.Errorf("%w: %s", errNoManifest, tag)
		}
		if !reflect.DeepEqual(manifest.Grid, grid) {
			return fmt.Errorf("%w: %s", baseline.ErrOtherGrid, tag)
		}
	case ok:
		grid = manifest.Grid
	}
	if ok {
		if err := baseline.Unaccounted(tag); err != nil {
			return err
		}
	}
	runs, err := matrixRuns(tag)
	if err != nil {
		return err
	}
	aside, err := setAside(tag)
	if err != nil {
		return err
	}
	return printMatrix(out, grid, prereg.Predictions, runs, aside)
}

// preregOf is the preregistration a results tag is read against: for a baseline
// the one under its git tag, whatever the working tree says by now, and only
// while the tag holds what the first start, at the commit started, ran under.
func preregOf(ctx context.Context, root, tag, started string) (baseline.Prereg, error) {
	if !baseline.IsBaselineTag(tag) {
		return baseline.Load(filepath.Join(root, baseline.File))
	}
	if !baseline.Numbered(tag) {
		return baseline.Prereg{}, fmt.Errorf("the tag %q is %w", tag, errRestricted)
	}
	name := baseline.PreregTagFor(tag)
	body, err := gitIn(root)(ctx, "show", "refs/tags/"+name+":"+baseline.File)
	if err != nil {
		return baseline.Prereg{}, fmt.Errorf("%w: %s: %w", baseline.ErrNoPrereg, name, err)
	}
	// a tag without a start is refused by the caller, for its manifest
	if started != "" {
		then, err := gitIn(root)(ctx, "show", started+":"+baseline.File)
		if err != nil {
			return baseline.Prereg{}, fmt.Errorf("%w: %w", errMovedTag, err)
		}
		if then != body {
			return baseline.Prereg{}, fmt.Errorf("%w: %s differs from %s", errMovedTag, name, started)
		}
	}
	return baseline.Parse(strings.NewReader(body))
}

// setAside names the runs of the tag that were cut short and made again
func setAside(tag string) ([]string, error) {
	entries, err := os.ReadDir(baseline.AbortedDir(tag))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("matrix: %w", err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out, nil
}

// matrixRuns reads matrix.jsonl, which must hold the run of every directory of
// the tag and no other
func matrixRuns(tag string) ([]record, error) {
	byID, err := readMatrix(filepath.Join(tag, matrixFile))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tag)
	if err != nil {
		return nil, fmt.Errorf("matrix: %w", err)
	}
	dirs := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirs++
		events, err := history.ReadFile(filepath.Join(tag, e.Name(), history.File))
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %w", errStale, e.Name(), err)
		}
		if _, ok := byID[events[0].RunID]; !ok {
			return nil, fmt.Errorf("%w: the run of %s is not in %s", errStale, e.Name(), matrixFile)
		}
	}
	if byID == nil || dirs != len(byID) {
		return nil, fmt.Errorf("%w: %d run directories, %d in %s", errStale, dirs, len(byID), matrixFile)
	}
	return slices.Collect(maps.Values(byID)), nil
}

// flagCount is the secondary flags of one cell
type flagCount struct{ over, under int }

func printMatrix(out io.Writer, grid baseline.Grid, predictions map[baseline.Key]baseline.Prediction, runs []record,
	aside []string,
) error {
	records := make([]nemesis.Record, 0, len(runs))
	flagged := map[baseline.Key]flagCount{}
	verdicts := map[baseline.Key][]string{}
	for _, r := range runs {
		records = append(records, nemesis.Record{
			Column: r.Column, Task: r.Task, Fault: r.Fault, Effect: r.Effect, Arm: r.Arm, Verdict: r.Verdict,
		})
		key := baseline.Key{Column: r.Column, Fault: nemesis.CellFault(r.Task, r.Fault, r.Effect), Effect: r.Effect}
		n := flagged[key]
		if slices.Contains(r.Flags, "OVERCLAIM") {
			n.over++
		}
		if slices.Contains(r.Flags, "UNDERCLAIM") {
			n.under++
		}
		flagged[key] = n
		if r.Arm == nemesis.ArmDirect {
			verdicts[key] = append(verdicts[key], r.Verdict)
		}
	}
	measured := map[baseline.Key]nemesis.Cell{}
	var extra []nemesis.Cell
	for _, c := range nemesis.Summarize(records) {
		if c.Arm != nemesis.ArmDirect {
			extra = append(extra, c)
			continue
		}
		measured[baseline.Key{Column: c.Column, Fault: c.Fault, Effect: c.Effect}] = c
	}

	var lines strings.Builder
	var void []error
	var total, run, na, missing, short, noValid, over int
	// by the label of the line: what was predicted, what follows from a seen
	// cell, what was seen
	var surprised, judged [3]int
	labels := [3]string{"guess", "extrapolated", "observed"}
	for _, cell := range grid.Cells(columnFor) {
		total++
		name := fmt.Sprintf("%s %s %s %s", cell.Column, cell.Fault, cell.Effect, nemesis.ArmDirect)
		got, ok := measured[cell.Key]
		delete(measured, cell.Key)
		if cell.NA != "" {
			na++
			if ok {
				extra = append(extra, got)
			}
			fmt.Fprintf(&lines, "%s: n/a: %s\n", name, cell.NA)
			continue
		}
		run++
		prediction, predicted := predictions[cell.Key]
		label := 0
		switch {
		case prediction.Extrapolated:
			label = 1
		case prediction.Observed:
			label = 2
		}
		said := ""
		if predicted {
			said = ", " + labels[label] + " " + prediction.Verdict
		}
		set := 0
		for i := range grid.N {
			for _, dir := range aside {
				if strings.HasPrefix(dir, cell.RunName(i)+".") {
					set++
				}
			}
		}
		if !ok {
			missing++
			fmt.Fprintf(&lines, "%s: MISSING, 0 of %d runs%s\n", name, grid.N, said)
			continue
		}
		n := flagged[cell.Key]
		fmt.Fprintf(&lines, "%s: %d of %d runs, INVALID %d, OK %s, DUPLICATE %s, LOST %s, OVERCLAIM %d, UNDERCLAIM %d",
			name, got.Runs, grid.N, got.Invalid, rate(got.OK), rate(got.Duplicate), rate(got.Lost), n.over, n.under)
		if got.Expected != "" {
			lines.WriteString(", expected " + got.Expected)
		}
		lines.WriteString(said)
		most := majority(got)
		if predicted && most != "" {
			judged[label]++
			if most != prediction.Verdict {
				surprised[label]++
				lines.WriteString(", surprise")
			}
		}
		if most == "" {
			noValid++
			lines.WriteString(", NO VALID RUNS")
		}
		if got.Runs < grid.N {
			short++
			lines.WriteString(", SHORT")
		}
		if got.Runs > grid.N {
			over++
			lines.WriteString(", MORE THAN N")
		}
		if got.Expected != "" {
			if _, wrong := baseline.Void(got.Expected, verdicts[cell.Key], got.Runs >= grid.N); wrong {
				void = append(void, fmt.Errorf("%w: %s: expected %s", errVoid, name, got.Expected))
				lines.WriteString(", VOID: expected " + got.Expected)
			}
		}
		fmt.Fprintf(&lines, ", set aside %d\n", set)
	}
	for _, c := range measured {
		extra = append(extra, c)
	}
	for _, c := range extra {
		fmt.Fprintf(&lines, "%s: %d runs, not in the grid\n", cellName(c), c.Runs)
	}
	fmt.Fprintf(&lines, "%d cells: %d run, %d n/a, %d void, %d missing, %d short of N, %d set aside\n",
		total, run, na, len(void), missing, short, len(aside))
	if len(predictions) > 0 {
		counts := make([]string, len(labels))
		for i, label := range labels {
			counts[i] = fmt.Sprintf("%s %d of %d", label, surprised[i], judged[i])
		}
		fmt.Fprintf(&lines, "surprises: %s. Only guess lines are predictions.\n", strings.Join(counts, ", "))
	}
	if _, err := io.WriteString(out, lines.String()); err != nil {
		return err
	}
	errs := void
	if missing+short > 0 {
		errs = append(errs, fmt.Errorf("%w: %d missing, %d short", errIncomplete, missing, short))
	}
	if len(extra)+over > 0 {
		errs = append(errs, fmt.Errorf("%w: %d not in the grid, %d cells over N", errExtra, len(extra), over))
	}
	if noValid > 0 {
		errs = append(errs, fmt.Errorf("%w: %d", errNoValid, noValid))
	}
	return errors.Join(errs...)
}

// majority is the verdict of more than half of a cell's valid runs, "mixed"
// when there is none and empty when no run is valid.
func majority(c nemesis.Cell) string {
	n := c.Runs - c.Invalid
	var most []string
	if 2*c.Duplicate.K > n {
		most = append(most, "DUPLICATE")
	}
	if 2*c.Lost.K > n {
		most = append(most, "LOST")
	}
	switch {
	case n == 0:
		return ""
	case len(most) > 0:
		return strings.Join(most, "+")
	case 2*c.OK.K > n:
		return "OK"
	}
	return "mixed"
}
