package nemesis

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// Faults of plan 6.3 that are not a plan of the double.
const (
	IntentionalRepeat     = "intentional_repeat"
	StorePartition        = "store_partition"
	Zombie                = "zombie"
	ConcurrentResume      = "concurrent_resume"
	GatewayKill           = "gateway_kill"
	GatewayStorePartition = "gateway_store_partition"
)

// Arms of the topology.
const (
	ArmDirect  = "direct"
	ArmGateway = "gateway"
)

const (
	actor        = "harness"
	pollInterval = 100 * time.Millisecond
	// for the dump and the cleanup of a run whose own deadline may have passed
	cleanupTimeout = time.Minute
)

// Errors a Spec that cannot run is reported with.
var (
	ErrSpec      = errors.New("bad run")
	ErrNoGateway = errors.New("the gateway arm needs sfgate, which arrives in phase 8")
	// ErrNotApplicable is a cell the matrix records as n/a.
	ErrNotApplicable = errors.New("the fault has no meaning in this column")
	ErrGatewayFault  = errors.New("gateway faults arrive in phase 10")
)

// Errors that make a run INVALID.
var (
	errNoBarrier   = errors.New("barrier not reached")
	errKillLate    = errors.New("the kill landed too late")
	errReleaseLate = errors.New("the release landed too late")
	errLedger      = errors.New("the double reported a ledger failure")
	errCopies      = errors.New("the hop did not deliver exactly one copy")
)

// Options are the harness settings of the phase 4 brief.
type Options struct {
	ClientTimeout time.Duration
	// LateDelay is what timeout_late waits after the release.
	LateDelay time.Duration
	// TailScale and TailAlpha shape the Pareto delay of timeout_late_tail, seeded
	// by Seed plus the run's index.
	TailScale time.Duration
	TailAlpha float64
	Seed      uint64
	// MaxBound is how long the ledger's clock must pass the last release.
	MaxBound    time.Duration
	BarrierWait time.Duration
	RunDeadline time.Duration
	// RecoveryMargin is how far past the column's timeouts store_partition keeps
	// the store cut and zombie the process stopped.
	RecoveryMargin time.Duration
}

// InterruptedRun starts the run_end error of a run the operator cut short.
const InterruptedRun = "interrupted"

// DefaultOptions returns the values the brief records.
func DefaultOptions() Options {
	return Options{
		ClientTimeout: 3 * time.Second,
		LateDelay:     4 * time.Second,
		TailScale:     4 * time.Second,
		TailAlpha:     2,
		Seed:          1,
		MaxBound:      6 * time.Second,
		BarrierWait:   30 * time.Second,
		RunDeadline:   5 * time.Minute,

		RecoveryMargin: 2 * time.Second,
	}
}

// recorder writes the history of one run and keeps the first failure
type recorder struct {
	w     *history.Writer
	runID string
	seq   uint64
	err   error
}

func (r *recorder) add(e history.Event) {
	e.RunID, e.Time, e.Seq, e.Actor = r.runID, time.Now(), r.seq+1, actor
	if err := r.w.Write(e); err != nil {
		r.err = errors.Join(r.err, err)
		return
	}
	r.seq++
}

// shorten keeps the harness user's home directory out of a history, which is
// committed
func shorten(msg string) string {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 2 {
		return msg
	}
	return strings.ReplaceAll(msg, home, "~")
}

// runOne makes one run and records it. What goes wrong in the run is written to
// its run_end, which makes it INVALID. The error returned is for what could not
// be recorded or cleaned up, after which the stack must not be used again.
func (h *Harness) runOne(ctx context.Context, s *Stack, p plan, index int) (err error) {
	dir := p.dir(index)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return fmt.Errorf("run directory: %w", err)
	}
	if h.OnRun != nil {
		if err := h.OnRun(p.name(index)); err != nil {
			return fmt.Errorf("record run: %w", err)
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, history.File), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("history: %w", err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	// opaque: a runtime under test must not read its fault or column from it
	rec := &recorder{w: history.NewWriter(f), runID: strings.ToLower(rand.Text())}
	h.logf("%s: run %s", p.name(index), rec.runID)
	rec.add(history.Event{
		Type: history.RunStart, Task: p.task.Name, TaskHash: p.task.Hash(),
		Column: p.spec.Column.Name(), Effect: p.spec.Effect, Arm: p.spec.Arm, Fault: string(p.fault),
	})

	runCtx, cancel := context.WithTimeout(ctx, h.Options.RunDeadline)
	defer cancel()
	cleanup, runErr := h.drive(runCtx, s, p, index, rec, dir)

	end := history.Event{Type: history.RunEnd}
	if runErr != nil {
		end.Error = shorten(runErr.Error())
		// only a run that the stop made fail is made again, one that failed on
		// its own stays INVALID
		if ctx.Err() != nil && errors.Is(runErr, context.Canceled) {
			end.Error = InterruptedRun + ": " + end.Error
		}
		h.logf("%s: INVALID: %v", p.name(index), runErr)
		// both files are always written, empty when the ledger cannot be read
		dumpCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		dump, dumpErr := s.store.Snapshot(dumpCtx)
		if dumpErr != nil {
			dump = ledger.Dump{}
		}
		err = errors.Join(err, ledger.WriteDump(dir, dump))
	}
	rec.add(end)
	return errors.Join(err, cleanup, rec.err, rec.w.Close())
}

// drive is the run between run_start and run_end. It writes the dump of a run
// that went through. cleanup is the failure to remove the runtime.
func (h *Harness) drive(ctx context.Context, s *Stack, p plan, index int, rec *recorder, dir string) (cleanup, err error) {
	if err := s.Reset(ctx); err != nil {
		return nil, err
	}
	runID := rec.runID
	if p.armed() {
		in := p.arm(h.Options, index, runID)
		var armed ledger.Armed
		if err := call(ctx, s.control, http.MethodPost, s.double+"/control/arm", in, &armed); err != nil {
			return nil, fmt.Errorf("arm: %w", err)
		}
		rec.add(history.Event{Type: history.FaultArmed, Fault: string(p.fault), DelayMS: armed.DelayMS})
	}

	runtime, err := p.spec.Column.Start(ctx, s.slot(), RunSpec{RunID: runID, Task: p.task})
	if err != nil {
		return nil, err
	}
	held := false
	var second Runtime
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		// a runtime that outlived its run would write into the next one. The
		// second goes first, it may use the first one's volume.
		if second != nil {
			cleanup = second.Close(ctx)
		}
		cleanup = errors.Join(cleanup, runtime.Close(ctx))
		if held {
			// the run is INVALID already, and Close of the stack ends the hold anyway
			_ = s.release(ctx, runID)
		}
	}()

	var ends endings
	waiting := []Runtime{runtime}
	if p.armed() {
		b, err := s.barrier(ctx, runID, h.Options.BarrierWait)
		if err != nil {
			return nil, err
		}
		held = true
		rec.add(history.Event{Type: history.BarrierReached, RequestID: b.RequestID})
		if err := runtime.ConfirmBarrier(ctx, b); err != nil {
			return nil, fmt.Errorf("confirm barrier: %w", err)
		}
		release := s.releaser(ctx, runID, rec, &held)
		switch string(p.fault) {
		case StorePartition, Zombie, ConcurrentResume:
			waiting, second, err = s.recover(ctx, p, h.Options, b, runtime, rec, release, &ends)
		default:
			err = s.apply(ctx, p, runID, b, runtime, rec, release)
		}
		if err != nil {
			return nil, err
		}
	}

	if err := ends.wait(ctx, rec, waiting...); err != nil {
		return nil, err
	}
	if err := ends.err(); err != nil {
		return nil, err
	}

	cut, err := s.quiesce(ctx, runID, h.Options.MaxBound)
	if err != nil {
		return nil, fmt.Errorf("quiesce: %w", err)
	}
	if p.fault == ledger.DuplicateDelivery {
		status, err := s.hop.status(ctx, runID)
		if err != nil {
			return nil, err
		}
		if status.Copies != 1 {
			return nil, fmt.Errorf("%w: %d", errCopies, status.Copies)
		}
	}
	dump, err := s.store.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	rec.add(history.Event{Type: history.Quiesced, LedgerTime: cut})
	return nil, ledger.WriteDump(dir, dump)
}

// releaser lets the held request go and records it
func (s *Stack) releaser(ctx context.Context, runID string, rec *recorder, held *bool) func() error {
	return func() error {
		if err := s.release(ctx, runID); err != nil {
			return fmt.Errorf("release: %w", err)
		}
		*held = false
		rec.add(history.Event{Type: history.FaultReleased})
		return nil
	}
}

// apply puts one of F1 to F7 on a run held at its barrier and releases it
func (s *Stack) apply(ctx context.Context, p plan, runID string, b ledger.Barrier, runtime Runtime, rec *recorder, release func() error) error {
	switch p.fault {
	case ledger.KillPre, ledger.KillPost:
		if err := s.kill(ctx, p, b, runtime, rec); err != nil {
			return err
		}
		if err := release(); err != nil {
			return err
		}
		if err := runtime.Resume(ctx); err != nil {
			return err
		}
		rec.add(history.Event{Type: history.RuntimeResumed})
		return nil
	case ledger.DuplicateDelivery:
		if err := s.hop.duplicate(ctx, runID); err != nil {
			return err
		}
	}
	// for the rest the fault is the double's own, and the release sets it off
	rec.add(history.Event{Type: history.FaultApplied})
	if err := release(); err != nil {
		return err
	}
	switch p.fault {
	case ledger.TimeoutPost, ledger.HTTP500Post, ledger.DuplicateDelivery:
		// the runtime is meant to see this answer. After its own timeout it sees a
		// plain timeout instead, under the name of another fault.
		now, err := s.store.Now(ctx)
		if err != nil {
			return err
		}
		if window := p.spec.Column.FaultWindow(); window > 0 && now.Sub(b.BarrierAt) > window {
			return fmt.Errorf("%w: %s after the barrier, the bound is %s", errReleaseLate, now.Sub(b.BarrierAt), window)
		}
	}
	return nil
}

// barrier long polls until the double holds the run's write
func (s *Stack) barrier(ctx context.Context, runID string, wait time.Duration) (ledger.Barrier, error) {
	var b ledger.Barrier
	wait = min(wait, ledger.MaxBarrierWait)
	target := fmt.Sprintf("%s/control/barrier?run_id=%s&wait_ms=%d", s.double, url.QueryEscape(runID), wait.Milliseconds())
	err := call(ctx, s.control, http.MethodGet, target, nil, &b)
	if isStatus(err, http.StatusRequestTimeout) {
		return ledger.Barrier{}, fmt.Errorf("%w within %s", errNoBarrier, wait)
	}
	return b, err
}

func (s *Stack) release(ctx context.Context, runID string) error {
	return call(ctx, s.control, http.MethodPost, s.double+"/control/release", map[string]string{"run_id": runID}, nil)
}

// settled waits until neither the hop nor the double holds anything of the run
func (s *Stack) settled(ctx context.Context, runID string) error {
	for {
		status, err := s.hop.status(ctx, runID)
		if err != nil {
			return err
		}
		var out struct {
			Pending []ledger.Pending     `json:"pending"`
			Errors  []ledger.LedgerError `json:"errors"`
		}
		if err := call(ctx, s.control, http.MethodGet, s.double+"/control/pending?run_id="+url.QueryEscape(runID), nil, &out); err != nil {
			return err
		}
		if len(out.Errors) > 0 {
			return fmt.Errorf("%w: %s: %s", errLedger, out.Errors[0].Op, out.Errors[0].Error)
		}
		if status.Outstanding == 0 && len(out.Pending) == 0 {
			return nil
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return fmt.Errorf("%d requests still pending: %w", len(out.Pending), err)
		}
	}
}

// quiesce returns the instant, on the ledger's clock, at which the run is over:
// nothing pending, and maxBound past the release and the runtime's end, both of
// which are behind the caller.
func (s *Stack) quiesce(ctx context.Context, runID string, maxBound time.Duration) (time.Time, error) {
	if err := s.settled(ctx, runID); err != nil {
		return time.Time{}, err
	}
	last, err := s.store.Now(ctx)
	if err != nil {
		return time.Time{}, err
	}
	for {
		now, err := s.store.Now(ctx)
		if err != nil {
			return time.Time{}, err
		}
		if now.Sub(last) > maxBound {
			break
		}
		if err := sleep(ctx, pollInterval); err != nil {
			return time.Time{}, err
		}
	}
	// a request may have arrived while the bound passed
	if err := s.settled(ctx, runID); err != nil {
		return time.Time{}, err
	}
	return s.store.Now(ctx)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
