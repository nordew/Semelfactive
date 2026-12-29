package nemesis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// ErrRunExists reports a run that was made already. Nothing is retried or
// written over.
var ErrRunExists = errors.New("run directory exists")

// ErrInterrupted reports a harness whose context ended before its runs were done.
var ErrInterrupted = errors.New("interrupted")

// imagesFile records, per tag, which images its runs were made with. A history
// has no field for it.
const imagesFile = "images.jsonl"

// Spec is one cell to run.
type Spec struct {
	Column Column
	Fault  string
	Effect string
	Arm    string
	Runs   int
	// Slots is how many stacks run at once. Each runs one run at a time.
	Slots int
	// Only holds the run indices to make, counted from 0, instead of 0 to
	// Runs-1. An index names the run's directory and seeds its draw.
	Only []int
}

func (s Spec) indices() []int {
	if s.Only != nil {
		return s.Only
	}
	out := make([]int, s.Runs)
	for i := range out {
		out[i] = i
	}
	return out
}

// Harness writes runs into Results/Tag.
type Harness struct {
	Docker *Docker
	// Root is the repository, where the images are built from and tasks lie.
	Root    string
	Results string
	Tag     string
	Options Options
	// Images holds the ids of images made earlier, by name as BuildAll gives
	// them. The runs are made from those and nothing is built or pulled. Nil
	// builds them.
	Images map[string]string
	// OnRun is told the name of each run once its directory is there, from every
	// slot at once. An error stops the slot.
	OnRun func(name string) error
	// Log receives progress. Nil is silent.
	Log io.Writer

	logMu sync.Mutex
}

func (h *Harness) logf(format string, args ...any) {
	if h.Log == nil {
		return
	}
	h.logMu.Lock()
	defer h.logMu.Unlock()
	_, _ = fmt.Fprintf(h.Log, format+"\n", args...) // progress only, the histories are the record
}

// plan is a Spec that was checked
type plan struct {
	spec Spec
	task tasks.Task
	// fault is what run_start names: none for F0r
	fault ledger.Fault
	tag   string
}

func (p plan) armed() bool { return p.fault != ledger.FaultNone }

// name is the run's directory, unique within a tag. The run id is not this.
func (p plan) name(index int) string {
	return RunName(p.spec.Column.Name(), p.spec.Fault, p.spec.Effect, p.spec.Arm, index)
}

// RunName is the directory of one run within its tag. index counts from 0.
func RunName(column, fault, effect, arm string, index int) string {
	return fmt.Sprintf("%s-%s-%s-%s-%03d", column, fault, effect, arm, index+1)
}

func (p plan) dir(index int) string { return filepath.Join(p.tag, p.name(index)) }

// arm is the double's plan for the fault. F8 to F10 are the harness's: the double
// only holds the write for them: before the commit for F8 and F10, after it for
// F9. F10 drops the write with the kill, so that a second effect can only come
// from two resumes that both send.
func (p plan) arm(o Options, index int, runID string) ledger.ArmRequest {
	in := ledger.ArmRequest{RunID: runID, Fault: p.fault}
	switch string(p.fault) {
	case StorePartition:
		in.Fault, in.DelayMS = ledger.TimeoutLate, 1
	case Zombie:
		in.Fault = ledger.KillPost
	case ConcurrentResume:
		in.Fault = ledger.KillPre
	}
	switch p.fault {
	case ledger.TimeoutLate:
		in.DelayMS = o.LateDelay.Milliseconds()
	case ledger.TimeoutLateTail:
		seed := o.Seed + uint64(index)
		in.ScaleMS, in.Alpha, in.Seed = o.TailScale.Milliseconds(), o.TailAlpha, &seed
	}
	return in
}

func (h *Harness) prepare(spec Spec) (plan, error) {
	bad := func(format string, args ...any) (plan, error) {
		return plan{}, fmt.Errorf("%w: "+format, append([]any{ErrSpec}, args...)...)
	}
	switch {
	case spec.Column == nil:
		return bad("no column")
	case spec.Runs < 1 || spec.Slots < 1 || (spec.Only != nil && len(spec.Only) != spec.Runs):
		return bad("needs at least one run and one slot")
	case h.Tag == "" || h.Tag == "." || h.Tag == ".." || strings.ContainsRune(h.Tag, '/'):
		return bad("tag %q is not a directory name", h.Tag)
	}
	// the runs would be written wherever a link points
	if info, err := os.Lstat(filepath.Join(h.Results, h.Tag)); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return bad("tag %q is a symlink", h.Tag)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return bad("tag %q: %w", h.Tag, err)
	}
	switch spec.Arm {
	case ArmDirect:
	case ArmGateway:
		return plan{}, ErrNoGateway
	default:
		return bad("unknown arm %q", spec.Arm)
	}
	p := plan{spec: spec, fault: ledger.Fault(spec.Fault), tag: filepath.Join(h.Results, h.Tag)}
	taskName := spec.Effect + "-once"
	switch spec.Fault {
	case IntentionalRepeat:
		p.fault, taskName = ledger.FaultNone, spec.Effect+repeatSuffix
	case string(ledger.FaultNone), string(ledger.KillPre), string(ledger.KillPost), string(ledger.TimeoutPost),
		string(ledger.HTTP500Post), string(ledger.TimeoutLate), string(ledger.TimeoutLateTail), string(ledger.DuplicateDelivery):
	case StorePartition, Zombie, ConcurrentResume:
		if reason, na := NotApplicable(spec.Column, spec.Fault); na {
			return plan{}, fmt.Errorf("%s %s: %w: %s", spec.Column.Name(), spec.Fault, ErrNotApplicable, reason)
		}
	case GatewayKill, GatewayStorePartition:
		return plan{}, fmt.Errorf("%s: %w", spec.Fault, ErrGatewayFault)
	default:
		return bad("unknown fault %q", spec.Fault)
	}
	var err error
	if p.task, err = tasks.Load(filepath.Join(h.Root, "tasks"), taskName); err != nil {
		return bad("effect %q: %w", spec.Effect, err)
	}
	return p, nil
}

// recordImages appends the images of a cell's runs to the tag's record
func recordImages(tag string, runs []string, images Images) error {
	line, err := json.Marshal(struct {
		Runs []string `json:"runs"`
		Images
	}{runs, images})
	if err != nil {
		return fmt.Errorf("record images: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(tag, imagesFile), os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return fmt.Errorf("record images: %w", err)
	}
	_, err = f.Write(append(line, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("record images: %w", err)
	}
	return nil
}

// images are those of the cell's runs, built now unless they were made earlier.
// It sets the adapter's image on the plan's column.
func (h *Harness) images(ctx context.Context, p *plan) (images Images, topology Topology, err error) {
	a, adapter := p.spec.Column.(AdapterColumn)
	if h.Images != nil {
		images, err = h.Docker.pinned(ctx, h.Images, p.spec.Column)
	} else if images, err = h.Docker.BuildImages(ctx, h.Root); err == nil && adapter {
		var built AdapterColumn
		built, err = a.build(ctx, h.Docker, h.Root)
		images.Runtime = built.container.Image
	}
	if err != nil {
		return Images{}, Topology{}, err
	}
	if adapter {
		a.container.Image, topology = images.Runtime, a.topologyFor(p.task)
		p.spec.Column = a
	}
	return images, topology, nil
}

// Run makes the runs of one cell. A run that went wrong is recorded and is not
// an error here: it grades INVALID. Nothing is retried. An ended ctx is an error
// whatever the runs did.
func (h *Harness) Run(ctx context.Context, spec Spec) (err error) {
	p, err := h.prepare(spec)
	if err != nil {
		return err
	}
	indices := spec.indices()
	for _, i := range indices {
		if _, err := os.Lstat(p.dir(i)); err == nil {
			return fmt.Errorf("%w: %s", ErrRunExists, p.dir(i))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.MkdirAll(p.tag, 0o755); err != nil {
		return err
	}
	defer func() {
		if ctx.Err() != nil {
			err = fmt.Errorf("%w: %w", ErrInterrupted, errors.Join(ctx.Err(), err))
		}
	}()
	images, topology, err := h.images(ctx, &p)
	if err != nil {
		return err
	}
	names := make([]string, spec.Runs)
	for i, index := range indices {
		names[i] = p.name(index)
	}
	if err := recordImages(p.tag, names, images); err != nil {
		return err
	}

	stacks := make([]*Stack, min(spec.Slots, spec.Runs))
	defer func() {
		for _, s := range stacks {
			if s != nil {
				err = errors.Join(err, s.Down(ctx))
			}
		}
	}()
	errs := make([]error, len(stacks))
	var wg sync.WaitGroup
	for i := range stacks {
		wg.Go(func() { stacks[i], errs[i] = UpWith(ctx, h.Docker, newProjectName(), images, topology) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}

	next := make(chan int, spec.Runs)
	for _, i := range indices {
		next <- i
	}
	close(next)
	for i, s := range stacks {
		wg.Go(func() {
			for index := range next {
				if errs[i] = ctx.Err(); errs[i] != nil {
					return
				}
				if errs[i] = h.runOne(ctx, s, p, index); errs[i] != nil {
					return
				}
				h.logf("%s: done", p.name(index))
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
