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
}

// Harness writes runs into Results/Tag.
type Harness struct {
	Docker *Docker
	// Root is the repository, where the images are built from and tasks lie.
	Root    string
	Results string
	Tag     string
	Options Options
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
	return fmt.Sprintf("%s-%s-%s-%s-%03d", p.spec.Column.Name(), p.spec.Fault, p.spec.Effect, p.spec.Arm, index+1)
}

func (p plan) dir(index int) string { return filepath.Join(p.tag, p.name(index)) }

func (p plan) arm(o Options, index int, runID string) ledger.ArmRequest {
	in := ledger.ArmRequest{RunID: runID, Fault: p.fault}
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
	case spec.Runs < 1 || spec.Slots < 1:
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
		return plan{}, fmt.Errorf("%s: %w", spec.Fault, ErrNoEndToEnd)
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

// Run makes the runs of one cell. A run that went wrong is recorded and is not
// an error here: it grades INVALID. Nothing is retried. An ended ctx is an error
// whatever the runs did.
func (h *Harness) Run(ctx context.Context, spec Spec) (err error) {
	p, err := h.prepare(spec)
	if err != nil {
		return err
	}
	for i := range spec.Runs {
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
	images, err := h.Docker.BuildImages(ctx, h.Root)
	if err != nil {
		return err
	}
	var topology Topology
	if a, ok := p.spec.Column.(AdapterColumn); ok {
		if a, err = a.build(ctx, h.Docker, h.Root); err != nil {
			return err
		}
		p.spec.Column, images.Runtime, topology = a, a.container.Image, a.topologyFor(p.task)
	}
	names := make([]string, spec.Runs)
	for i := range names {
		names[i] = p.name(i)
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
	for i := range spec.Runs {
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
