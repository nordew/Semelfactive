package baseline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/internal/nemesis"
)

// ErrVoid stops the runner: a canary run did not come out as fixed.
var ErrVoid = errors.New("a canary cell is wrong, the run tag is void")

// ErrCanaryIncomplete keeps the adapter cells from starting: a void found after
// their results were seen would be too late.
var ErrCanaryIncomplete = errors.New("canary cells are not complete, no adapter cell was started")

// aborted is where runs that a stop cut short are kept, beside the tag
const aborted = ".aborted"

// AbortedDir is where the runs of tag that were cut short are moved to.
func AbortedDir(tag string) string { return tag + aborted }

// Runner fills a results tag with the cells of a grid. It can be stopped and
// started again: a finished run is never made again or written over.
type Runner struct {
	// Tag is the directory of the results tag.
	Tag   string
	N     int
	Cells []Cell
	// Run makes the runs of a cell at the given indices.
	Run func(ctx context.Context, c Cell, indices []int) error
	// Verdict grades one run directory.
	Verdict func(dir string) (string, error)
	Log     io.Writer

	// guards the manifest, which the slots of a cell write at once
	mu sync.Mutex
}

// Made records a run whose directory is there.
func (r *Runner) Made(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RecordMade(r.Tag, name)
}

// there says whether the runs the tag made are all in it or set aside, and
// records those in it that a stop kept from being recorded
func (r *Runner) there() error {
	var present []string
	for _, c := range r.Cells {
		if c.NA != "" {
			continue
		}
		for i := range r.N {
			if _, err := os.Lstat(filepath.Join(r.Tag, c.RunName(i))); err == nil {
				present = append(present, c.RunName(i))
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	m, _, err := ReadManifest(r.Tag)
	if err != nil {
		return err
	}
	aside, err := os.ReadDir(AbortedDir(r.Tag))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, name := range m.Made {
		if slices.Contains(present, name) || slices.ContainsFunc(aside, func(e os.DirEntry) bool {
			return strings.HasPrefix(e.Name(), name+".")
		}) {
			continue
		}
		return fmt.Errorf("%w: %s", ErrRunGone, name)
	}
	if len(present) == 0 {
		return nil
	}
	return RecordMade(r.Tag, present...)
}

// State says which indices of a cell have no finished run. It moves the
// directory of a run that was cut short out of the way.
func (r *Runner) State(c Cell) (missing []int, err error) {
	for i := range r.N {
		dir := filepath.Join(r.Tag, c.RunName(i))
		done, exists, err := finished(dir)
		if err != nil {
			return nil, err
		}
		if done {
			continue
		}
		if exists {
			if err := r.setAside(dir); err != nil {
				return nil, err
			}
		}
		missing = append(missing, i)
	}
	return missing, nil
}

// Finished counts the finished runs of a cell and changes nothing.
func (r *Runner) Finished(c Cell) (int, error) {
	n := 0
	for i := range r.N {
		done, _, err := finished(filepath.Join(r.Tag, c.RunName(i)))
		if err != nil {
			return 0, err
		}
		if done {
			n++
		}
	}
	return n, nil
}

// finished says whether a run directory holds a run that ended on its own. A
// history with no run_end, or one that says the operator cut the run, does not.
// Any other history that cannot be read is an error: it must not be replaced.
func finished(dir string) (done, exists bool, err error) {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	events, err := history.ReadFile(filepath.Join(dir, history.File))
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, history.ErrEmpty) ||
		errors.Is(err, history.ErrTruncated) || errors.Is(err, history.ErrIncomplete):
		return false, true, nil
	case err != nil:
		return false, true, err
	case strings.HasPrefix(events[len(events)-1].Error, nemesis.InterruptedRun):
		return false, true, nil
	}
	if _, err := ledger.ReadDump(dir); err != nil {
		return false, true, fmt.Errorf("%s: %w", dir, err)
	}
	return true, true, nil
}

func (r *Runner) setAside(dir string) error {
	to := AbortedDir(r.Tag)
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	for k := 1; ; k++ {
		target := filepath.Join(to, fmt.Sprintf("%s.%d", filepath.Base(dir), k))
		if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
			return os.Rename(dir, target)
		} else if err != nil {
			return err
		}
	}
}

// Void says whether a canary cell is wrong, from the verdicts of its finished
// runs, and why. An INVALID run is excluded as in any cell. The cell is void on
// a valid run with another verdict, or with no valid run once all N are made.
func Void(want string, verdicts []string, complete bool) (why string, void bool) {
	valid := 0
	for i, v := range verdicts {
		if strings.Contains(v, "INVALID") {
			continue
		}
		valid++
		if v != want {
			return fmt.Sprintf("run %d is %s, expected %s", i+1, v, want), true
		}
	}
	if complete && valid == 0 {
		return "no valid run, expected " + want, true
	}
	return "", false
}

// check fails on a void canary cell
func (r *Runner) check(c Cell) error {
	want, ok := nemesis.Expected(c.Column, c.Fault)
	if !ok {
		return nil
	}
	// one entry per run index, so that a message names the run
	verdicts := make([]string, r.N)
	complete := true
	for i := range r.N {
		dir := filepath.Join(r.Tag, c.RunName(i))
		done, _, err := finished(dir)
		if err != nil {
			return err
		}
		if !done {
			complete, verdicts[i] = false, "INVALID"
			continue
		}
		if verdicts[i], err = r.Verdict(dir); err != nil {
			return err
		}
	}
	if why, void := Void(want, verdicts, complete); void {
		return fmt.Errorf("%w: %s %s %s: %s", ErrVoid, c.Column, c.Fault, c.Effect, why)
	}
	return nil
}

// Execute runs every cell that is short of N, the canary cells first and no
// other before all of those are complete and as fixed. A cell that fails is
// reported at the end and does not stop the others. A void canary cell or a lost
// image stops everything.
func (r *Runner) Execute(ctx context.Context) error {
	if err := Unaccounted(r.Tag); err != nil {
		return err
	}
	if err := r.there(); err != nil {
		return err
	}
	var canaries, others []Cell
	// the verdicts already on disk, so that a restart on a void tag runs nothing
	for _, c := range r.Cells {
		if c.NA != "" {
			continue
		}
		if err := r.check(c); err != nil {
			return err
		}
		if _, ok := CanaryKind(c.Column); ok {
			canaries = append(canaries, c)
		} else {
			others = append(others, c)
		}
	}
	var failed []error
	if err := r.fill(ctx, canaries, &failed); err != nil {
		return err
	}
	for _, c := range canaries {
		n, err := r.Finished(c)
		if err != nil {
			return err
		}
		if n < r.N {
			return errors.Join(fmt.Errorf("%w: %s %s %s has %d of %d runs", ErrCanaryIncomplete, c.Column, c.Fault, c.Effect, n, r.N),
				errors.Join(failed...))
		}
	}
	if err := r.fill(ctx, others, &failed); err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d cells failed:\n%w", len(failed), errors.Join(failed...))
	}
	return nil
}

// fill makes the missing runs of the cells. It adds a failed cell to failed and
// returns what stops the whole tag.
func (r *Runner) fill(ctx context.Context, cells []Cell, failed *[]error) error {
	for _, c := range cells {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := c.Column + " " + c.Fault + " " + c.Effect
		missing, err := r.State(c)
		if err != nil {
			*failed = append(*failed, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if len(missing) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(r.Log, "cell %s: %d runs to make\n", name, len(missing)) // progress only
		names := make([]string, len(missing))
		for i, index := range missing {
			names[i] = c.RunName(index)
		}
		if err := RecordRuns(r.Tag, names); err != nil {
			return err
		}
		err = r.Run(ctx, c, missing)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ctxErr, err)
		}
		if errors.Is(err, nemesis.ErrImageGone) {
			return errors.Join(fmt.Errorf("%s: %w", name, err), errors.Join(*failed...))
		}
		if err != nil {
			*failed = append(*failed, fmt.Errorf("%s: %w", name, err))
			_, _ = fmt.Fprintf(r.Log, "cell %s: failed: %v\n", name, err) // reported again at the end
		}
		if err := r.check(c); err != nil {
			return errors.Join(err, errors.Join(*failed...))
		}
	}
	return nil
}
