package ledger

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Ledger is what a Double needs from its store.
type Ledger interface {
	Receive(ctx context.Context, r Request) error
	Commit(ctx context.Context, e Effect) error
	MarkBarrier(ctx context.Context, requestID string, at time.Time) error
	MarkReleased(ctx context.Context, requestID string, at time.Time) error
	Settle(ctx context.Context, r Request) error
	Pending(ctx context.Context, runID string) ([]Pending, error)
	Count(ctx context.Context, service, op, businessKey string, minAge time.Duration) (int, error)
}

// Config tunes a Double. The zero value is usable.
type Config struct {
	// Reads holds the read path per service name. A missing service reads immediately.
	Reads map[string]ReadPath
	// MaxHold ends a request the harness never releases.
	MaxHold time.Duration
	// Logger receives errors that no HTTP reply can carry.
	Logger *slog.Logger
}

const (
	defaultMaxHold  = 10 * time.Minute
	dbTimeout       = 10 * time.Second
	firstRetry      = 100 * time.Millisecond
	maxRetryBackoff = 5 * time.Second
	maxPlans        = 1000
	maxErrors       = 1000
)

var (
	errArmed       = errors.New("run already has an open fault plan")
	errNotArmed    = errors.New("run is not armed")
	errNotHeld     = errors.New("no request is held at the barrier")
	errAbandoned   = errors.New("request abandoned before release")
	errInterrupted = errors.New("double is shutting down")
	errTooMany     = errors.New("too many open fault plans")
)

// LedgerError is a failed ledger call. A run that has one says nothing about its runtime.
type LedgerError struct {
	RunID     string    `json:"run_id"`
	RequestID string    `json:"request_id"`
	Op        string    `json:"op"`
	Error     string    `json:"error"`
	At        time.Time `json:"at"`
}

// Barrier describes a request held at its barrier.
type Barrier struct {
	RunID     string    `json:"run_id"`
	RequestID string    `json:"request_id"`
	Fault     Fault     `json:"fault"`
	DelayMS   int64     `json:"delay_ms,omitempty"`
	BarrierAt time.Time `json:"barrier_at"`
}

// plan is the fault of one run. Its fields are guarded by Double.mu until
// reached is closed, after which info is read only.
type plan struct {
	fault   Fault
	delay   time.Duration
	seq     uint64 // order of arming, for eviction
	taken   bool
	closed  bool // released or given up, so the run can be armed again
	info    Barrier
	reached chan struct{}
	release chan struct{}
}

// Double is the three service doubles and their control API.
type Double struct {
	ledger Ledger
	cfg    Config
	// life ends at Close
	life    context.Context
	end     context.CancelFunc
	retries sync.WaitGroup

	mu     sync.Mutex
	plans  map[string]*plan
	armed  uint64
	errors []LedgerError
}

// NewDouble returns a Double on ledger. Call Close before shutting its servers down.
func NewDouble(ledger Ledger, cfg Config) *Double {
	if cfg.MaxHold <= 0 {
		cfg.MaxHold = defaultMaxHold
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	life, end := context.WithCancel(context.Background())
	return &Double{ledger: ledger, cfg: cfg, life: life, end: end, plans: map[string]*plan{}}
}

// Close ends every held or delayed request so that shutdown does not wait for
// them, and stops the settle retries.
func (d *Double) Close() {
	// under the lock, so that no retry can start once Wait has
	d.mu.Lock()
	d.end()
	d.mu.Unlock()
	d.retries.Wait()
}

func (d *Double) stopped() bool { return d.life.Err() != nil }

func (d *Double) arm(in ArmRequest) (time.Duration, error) {
	delay, err := in.delay()
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	old := d.plans[in.RunID]
	if old != nil && !old.closed {
		return 0, errArmed
	}
	if old == nil && len(d.plans) >= maxPlans && !d.evict() {
		return 0, errTooMany
	}
	d.armed++
	d.plans[in.RunID] = &plan{fault: in.Fault, delay: delay, seq: d.armed, reached: make(chan struct{}), release: make(chan struct{})}
	return delay, nil
}

// evict drops the oldest closed plan. The caller holds d.mu.
func (d *Double) evict() bool {
	var runID string
	var oldest *plan
	for id, p := range d.plans {
		if p.closed && (oldest == nil || p.seq < oldest.seq) {
			runID, oldest = id, p
		}
	}
	if oldest == nil {
		return false
	}
	delete(d.plans, runID)
	return true
}

func (d *Double) plan(runID string) *plan {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.plans[runID]
}

// take gives the run's plan to the first write that asks, and nil to all later ones
func (d *Double) take(runID string) *plan {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.plans[runID]
	if p == nil || p.taken {
		return nil
	}
	p.taken = true
	return p
}

// finish closes the plan and reports whether it was still open
func (d *Double) finish(p *plan) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	open := !p.closed
	p.closed = true
	return open
}

func (d *Double) releaseRun(runID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	// an acknowledged release must not be followed by a hold that was interrupted
	if d.stopped() {
		return errInterrupted
	}
	p := d.plans[runID]
	if p == nil {
		return errNotArmed
	}
	select {
	case <-p.reached:
	default:
		return errNotHeld
	}
	if p.closed {
		return errNotHeld
	}
	p.closed = true
	close(p.release)
	return nil
}

// action is how the HTTP layer ends a write
type action int

const (
	answerOK action = iota
	answer500
	cutConnection
)

// apply runs one write under the run's fault plan. ctx must outlive the caller's
// connection: a client that gives up does not undo a late commit.
func (d *Double) apply(ctx context.Context, runID string, e Effect) (_ action, err error) {
	p := d.take(runID)
	fault := FaultNone
	if p != nil {
		fault = p.fault
		defer d.finish(p)
	}

	var reqs []Request
	// settled before the reply is written, so a caller never sees a reply for a pending request
	defer func() {
		for _, req := range reqs {
			err = errors.Join(err, d.settle(ctx, req))
		}
	}()
	// deliver logs one received request. It is queued for settling first, because
	// an insert that reports an error may still have landed.
	deliver := func(id string) (Request, error) {
		req := Request{ID: id, RunID: runID, ReceivedAt: time.Now(), Fault: fault}
		reqs = append(reqs, req)
		return req, d.call(ctx, req, "receive", func(ctx context.Context) error { return d.ledger.Receive(ctx, req) })
	}
	commit := func(req Request) error {
		delivered := e
		delivered.RequestID = req.ID
		return d.call(ctx, req, "commit", func(ctx context.Context) error { return d.ledger.Commit(ctx, delivered) })
	}

	req, err := deliver(e.RequestID)
	if err != nil {
		return answer500, err
	}
	// hold reports the barrier for the first delivery and keeps every delivery at it
	hold := func() error { return d.hold(ctx, p, reqs) }

	switch fault {
	case FaultNone:
		if err := commit(req); err != nil {
			return answer500, err
		}
		return answerOK, nil
	case KillPre:
		return cutConnection, hold()
	case KillPost, TimeoutPost, HTTP500Post, DuplicateDelivery:
		if err := commit(req); err != nil {
			return answer500, err
		}
		if fault == DuplicateDelivery {
			again, err := deliver(newRequestID())
			if err != nil {
				return answer500, err
			}
			if err := commit(again); err != nil {
				return answer500, err
			}
		}
		after := answerOK
		switch fault {
		case TimeoutPost:
			after = cutConnection
		case HTTP500Post:
			after = answer500
		}
		// an abandoned request must not be answered as if the fault had run
		if err := hold(); err != nil {
			return cutConnection, err
		}
		return after, nil
	case TimeoutLate, TimeoutLateTail:
		if err := hold(); err != nil {
			return cutConnection, err
		}
		select {
		case <-time.After(p.delay):
		case <-d.life.Done():
			return cutConnection, errInterrupted
		}
		if err := commit(req); err != nil {
			return answer500, err
		}
		return answerOK, nil
	default:
		return answer500, fmt.Errorf("no behaviour for fault %q", fault)
	}
}

// hold reports the barrier and blocks until the harness releases it
func (d *Double) hold(ctx context.Context, p *plan, reqs []Request) error {
	at := time.Now()
	for _, req := range reqs {
		err := d.call(ctx, req, "mark_barrier", func(ctx context.Context) error { return d.ledger.MarkBarrier(ctx, req.ID, at) })
		if err != nil {
			return err
		}
	}
	p.info = Barrier{RunID: reqs[0].RunID, RequestID: reqs[0].ID, Fault: p.fault, DelayMS: p.delay.Milliseconds(), BarrierAt: at}
	limit := time.After(d.cfg.MaxHold)
	close(p.reached)
	if err := d.wait(p, limit); err != nil {
		return err
	}
	released := time.Now()
	for _, req := range reqs {
		// release was already acknowledged, so the fault goes on. call records the failure.
		_ = d.call(ctx, req, "mark_released", func(ctx context.Context) error { return d.ledger.MarkReleased(ctx, req.ID, released) })
	}
	return nil
}

// wait returns nil once the plan is released. A release that was acknowledged
// wins over a limit that expired at the same moment.
func (d *Double) wait(p *plan, limit <-chan time.Time) error {
	select {
	case <-p.release:
	case <-limit:
		if d.finish(p) {
			return errAbandoned
		}
	case <-d.life.Done():
		return errInterrupted
	}
	return nil
}

// call runs one ledger call for a request and records its failure for the harness
func (d *Double) call(ctx context.Context, req Request, name string, op func(context.Context) error) error {
	err := d.db(ctx, op)
	if err != nil {
		d.record(req, name, err)
	}
	return err
}

func (d *Double) record(req Request, op string, err error) {
	d.cfg.Logger.Error(op, "run_id", req.RunID, "request_id", req.ID, "err", err)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.errors) == maxErrors {
		d.errors = d.errors[1:]
	}
	d.errors = append(d.errors, LedgerError{RunID: req.RunID, RequestID: req.ID, Op: op, Error: err.Error(), At: time.Now()})
}

// errorsFor lists the recorded errors of one run, or of every run when runID is empty
func (d *Double) errorsFor(runID string) []LedgerError {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []LedgerError{}
	for _, e := range d.errors {
		if runID == "" || e.RunID == runID {
			out = append(out, e)
		}
	}
	return out
}

// settle ends a request. A failure is retried in the background until Close,
// or the row would block quiescence until the next start.
func (d *Double) settle(ctx context.Context, req Request) error {
	op := func(ctx context.Context) error { return d.ledger.Settle(ctx, req) }
	err := d.call(ctx, req, "settle", op)
	if err == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.stopped() {
		d.retries.Go(func() { d.retry(op) })
	}
	return err
}

func (d *Double) retry(op func(context.Context) error) {
	for backoff := firstRetry; ; backoff = min(2*backoff, maxRetryBackoff) {
		select {
		case <-d.life.Done():
			return
		case <-time.After(backoff):
		}
		// the first failure is already recorded
		if d.db(d.life, op) == nil {
			return
		}
	}
}

func (d *Double) db(ctx context.Context, op func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return op(ctx)
}

// newRequestID is a random (version 4) UUID
func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // documented never to fail
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
