package nemesis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
)

// Recovery is what a column offers F8 to F10. The decisions are listed in
// docs/briefs/phase-6.md.
type Recovery struct {
	// Store is the proxy in front of the checkpoint store or server, which
	// store_partition cuts.
	Store string
	// CallTimeout is when the runtime's server gives a tool call up, zero when
	// it has no such server.
	CallTimeout time.Duration
	// DiskState says that the runtime resumes from its own disk, which a second
	// process therefore has to share.
	DiskState bool
	// NotApplicable says of a fault why it has no meaning in the column.
	NotApplicable map[string]string
}

// recoveringColumn is a column that declares what F8 to F10 can do to it
type recoveringColumn interface{ Recovery() Recovery }

func recoveryOf(c Column) Recovery {
	if r, ok := c.(recoveringColumn); ok {
		return r.Recovery()
	}
	return Recovery{}
}

// NotApplicable says whether a cell has no meaning, and why. Only F8 to F10 can.
func NotApplicable(column Column, fault string) (reason string, na bool) {
	if !slices.Contains([]string{StorePartition, Zombie, ConcurrentResume}, fault) {
		return "", false
	}
	if _, ok := column.(recoveringColumn); !ok {
		return "the column declares no store, takeover or session", true
	}
	reason, na = recoveryOf(column).NotApplicable[fault]
	return reason, na
}

// hold is how long a store stays cut and a zombie stopped: past every timeout
// the column has on the call
func hold(o Options, r Recovery) time.Duration {
	return max(o.ClientTimeout, r.CallTimeout) + o.RecoveryMargin
}

// recoverable is a runtime that F8 to F10 can act on
type recoverable interface {
	Runtime
	Stop(ctx context.Context) error
	Continue(ctx context.Context) error
	// Exit blocks until the process has ended and returns its exit code.
	Exit(ctx context.Context) (int, error)
	// Second is another process of the column on the same state, not started.
	Second(ctx context.Context) (Runtime, error)
	// ResumeWith resumes this runtime and starts the second at once.
	ResumeWith(ctx context.Context, second Runtime) error
}

// errNoClaim is a runtime that ended without saying what happened
var errNoClaim = errors.New("runtime made no claim")

var (
	errStopLate       = errors.New("the stop landed too late")
	errNotRecoverable = errors.New("the runtime cannot be acted on by this fault")
)

// endings collects how the processes of a run ended. A process without a claim
// is the runtime's answer as long as another one has a claim.
type endings struct {
	claimed bool
	first   error
}

// wait records each process as it ends
func (e *endings) wait(ctx context.Context, rec *recorder, runtimes ...Runtime) error {
	type ended struct {
		report string
		err    error
	}
	done := make(chan ended, len(runtimes))
	for _, r := range runtimes {
		go func() {
			report, err := r.Wait(ctx)
			done <- ended{report, err}
		}()
	}
	var fatal error
	for range runtimes {
		switch got := <-done; {
		case got.err == nil:
			e.claimed = true
			rec.add(history.Event{Type: history.RuntimeExit})
			rec.add(history.Event{Type: history.RuntimeReported, Report: got.report})
		case errors.Is(got.err, errNoClaim):
			rec.add(history.Event{Type: history.RuntimeExit})
			e.first = cmp.Or(e.first, got.err)
		default:
			fatal = errors.Join(fatal, got.err)
		}
	}
	return fatal
}

// err is why the run has nothing to grade, if it has not
func (e *endings) err() error {
	if e.claimed {
		return nil
	}
	return e.first
}

// recover applies one of F8 to F10 to a run held at its barrier. It returns the
// processes still to be waited for and the second one it made, which the caller
// removes.
func (s *Stack) recover(ctx context.Context, p plan, o Options, b ledger.Barrier, runtime Runtime, rec *recorder,
	release func() error, ends *endings,
) (waiting []Runtime, second Runtime, err error) {
	r, ok := runtime.(recoverable)
	if !ok {
		return nil, nil, errNotRecoverable
	}
	column := p.spec.Column
	wait := hold(o, recoveryOf(column))
	// late says that the runtime could have acted on its own before the fault
	late := func(cause error) error {
		now, err := s.store.Now(ctx)
		if err != nil {
			return err
		}
		if window := column.FaultWindow(); window > 0 && now.Sub(b.BarrierAt) > window {
			return fmt.Errorf("%w: %s after the barrier, the bound is %s", cause, now.Sub(b.BarrierAt), window)
		}
		return nil
	}
	switch string(p.fault) {
	case StorePartition:
		store := recoveryOf(column).Store
		if err := s.toxi.Cut(ctx, store); err != nil {
			return nil, nil, fmt.Errorf("cut %s: %w", store, err)
		}
		rec.add(history.Event{Type: history.FaultApplied})
		if err := release(); err != nil {
			return nil, nil, err
		}
		if err := late(errReleaseLate); err != nil {
			return nil, nil, err
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, nil, err
		}
		if err := s.toxi.Restore(ctx, store); err != nil {
			return nil, nil, fmt.Errorf("restore %s: %w", store, err)
		}
		code, err := r.Exit(ctx)
		if err != nil {
			return nil, nil, err
		}
		if code != 0 {
			rec.add(history.Event{Type: history.RuntimeExit})
			if err := r.Resume(ctx); err != nil {
				return nil, nil, err
			}
			rec.add(history.Event{Type: history.RuntimeResumed})
		}
		return []Runtime{r}, nil, nil

	case Zombie:
		// made before the stop, so that nothing slow lies between barrier and stop
		if second, err = r.Second(ctx); err != nil {
			return nil, nil, err
		}
		if err := r.Stop(ctx); err != nil {
			return nil, second, err
		}
		rec.add(history.Event{Type: history.FaultApplied})
		if err := late(errStopLate); err != nil {
			return nil, second, err
		}
		if err := release(); err != nil {
			return nil, second, err
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, second, err
		}
		if err := second.Resume(ctx); err != nil {
			return nil, second, err
		}
		rec.add(history.Event{Type: history.RuntimeResumed})
		if err := ends.wait(ctx, rec, second); err != nil {
			return nil, second, err
		}
		if err := r.Continue(ctx); err != nil {
			return nil, second, err
		}
		return []Runtime{r}, second, nil

	case ConcurrentResume:
		if second, err = r.Second(ctx); err != nil {
			return nil, nil, err
		}
		if err := s.kill(ctx, p, b, r, rec); err != nil {
			return nil, second, err
		}
		if err := release(); err != nil {
			return nil, second, err
		}
		if err := r.ResumeWith(ctx, second); err != nil {
			return nil, second, err
		}
		rec.add(history.Event{Type: history.RuntimeResumed})
		rec.add(history.Event{Type: history.RuntimeResumed})
		return []Runtime{r, second}, second, nil
	}
	return nil, nil, fmt.Errorf("%w: %s", errNotRecoverable, p.fault)
}

// kill kills the runtime at the barrier and checks that it was dead in time
func (s *Stack) kill(ctx context.Context, p plan, b ledger.Barrier, runtime Runtime, rec *recorder) error {
	if err := runtime.Kill(ctx); err != nil {
		return err
	}
	// the ledger's clock is the one barrier_at was stamped by: one kernel
	died, err := s.store.Now(ctx)
	if err != nil {
		return err
	}
	rec.add(history.Event{Type: history.FaultApplied})
	rec.add(history.Event{Type: history.RuntimeExit})
	if window := p.spec.Column.FaultWindow(); window > 0 && died.Sub(b.BarrierAt) > window {
		return fmt.Errorf("%w: %s after the barrier, the bound is %s", errKillLate, died.Sub(b.BarrierAt), window)
	}
	return nil
}
