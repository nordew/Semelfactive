// Package ledger is the ground truth of a run: the effects the service doubles
// committed, the requests they received and the faults they injected.
package ledger

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// ErrNotPending reports a commit for a request that was settled or never logged.
var ErrNotPending = errors.New("request is not pending")

// Request is one write received by a double.
type Request struct {
	ID         string
	RunID      string
	ReceivedAt time.Time
	Fault      Fault
}

// Effect is one committed write. An empty TraceID is stored as NULL.
type Effect struct {
	Service     string
	Op          string
	BusinessKey string
	PayloadHash []byte
	RequestID   string
	TraceID     string
}

// Pending is a request that is still held or whose commit is outstanding.
type Pending struct {
	RequestID  string    `json:"request_id"`
	RunID      string    `json:"run_id"`
	Fault      Fault     `json:"fault"`
	ReceivedAt time.Time `json:"received_at"`
}

// Store keeps the ledger in Postgres.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store on pool, which the caller closes.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ApplySchema creates the tables that do not exist yet.
func (s *Store) ApplySchema(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// concurrent CREATE TABLE IF NOT EXISTS can still collide in the catalog
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('semelfactive.schema'))"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	return nil
}

// Receive logs a request as pending.
func (s *Store) Receive(ctx context.Context, r Request) error {
	_, err := s.pool.Exec(ctx,
		"INSERT INTO request_log (request_id, run_id, received_at, fault, outcome) VALUES ($1, $2, $3, $4, 'pending')",
		r.ID, r.RunID, r.ReceivedAt, r.Fault)
	if err != nil {
		return fmt.Errorf("log request: %w", err)
	}
	return nil
}

// Commit writes the effect of a request that is still pending. It never
// deduplicates.
func (s *Store) Commit(ctx context.Context, e Effect) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// held until commit, so Settle cannot decide while the effect is still invisible
		var outcome string
		err := tx.QueryRow(ctx, "SELECT outcome FROM request_log WHERE request_id = $1 FOR UPDATE", e.RequestID).Scan(&outcome)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && outcome != "pending" {
			return fmt.Errorf("request %s: %w", e.RequestID, ErrNotPending)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO effect (service, op, business_key, payload_hash, request_id, trace_id)
			 VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))`,
			e.Service, e.Op, e.BusinessKey, e.PayloadHash, e.RequestID, e.TraceID)
		return err
	})
	if err != nil {
		return fmt.Errorf("commit effect: %w", err)
	}
	return nil
}

// MarkBarrier records when the request reached its barrier.
func (s *Store) MarkBarrier(ctx context.Context, requestID string, at time.Time) error {
	if _, err := s.pool.Exec(ctx, "UPDATE request_log SET barrier_at = $2 WHERE request_id = $1", requestID, at); err != nil {
		return fmt.Errorf("mark barrier: %w", err)
	}
	return nil
}

// MarkReleased records when the harness released the barrier.
func (s *Store) MarkReleased(ctx context.Context, requestID string, at time.Time) error {
	if _, err := s.pool.Exec(ctx, "UPDATE request_log SET released_at = $2 WHERE request_id = $1", requestID, at); err != nil {
		return fmt.Errorf("mark released: %w", err)
	}
	return nil
}

// Settle ends a request as committed or dropped. A request whose Receive has not
// landed is logged as dropped, so that a late insert is refused.
func (s *Store) Settle(ctx context.Context, r Request) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// waits for an insert of the same id that is still open
		_, err := tx.Exec(ctx,
			`INSERT INTO request_log (request_id, run_id, received_at, fault, outcome)
			 VALUES ($1, $2, $3, $4, 'dropped') ON CONFLICT (request_id) DO NOTHING`,
			r.ID, r.RunID, r.ReceivedAt, r.Fault)
		if err != nil {
			return err
		}
		// a row this transaction just inserted is not pending and stays as it is
		_, err = settlePending(ctx, tx, r.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("settle request: %w", err)
	}
	return nil
}

// SettleAll settles what an earlier process left pending and reports how many.
func (s *Store) SettleAll(ctx context.Context) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
		n, err = settlePending(ctx, tx, "")
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("settle leftover requests: %w", err)
	}
	return n, nil
}

// settlePending settles one pending request, or all of them when requestID is empty
func settlePending(ctx context.Context, tx pgx.Tx, requestID string) (int64, error) {
	rows, err := tx.Query(ctx,
		`SELECT request_id::text FROM request_log
		 WHERE outcome = 'pending' AND ($1 = '' OR request_id = NULLIF($1, '')::uuid) FOR UPDATE`, requestID)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	// a second statement, because only a new snapshot sees the effects of a commit
	// that the row lock made us wait for
	tag, err := tx.Exec(ctx,
		`UPDATE request_log r SET outcome =
		 CASE WHEN EXISTS (SELECT 1 FROM effect e WHERE e.request_id = r.request_id) THEN 'committed' ELSE 'dropped' END
		 WHERE r.request_id = ANY($1::uuid[])`, ids)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Pending lists pending requests of one run, or of every run when runID is empty.
func (s *Store) Pending(ctx context.Context, runID string) ([]Pending, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT request_id::text, run_id, fault, received_at FROM request_log
		 WHERE outcome = 'pending' AND ($1 = '' OR run_id = $1) ORDER BY received_at`, runID)
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Pending])
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	return out, nil
}

// Count counts the effects for a business key that are at least minAge old.
func (s *Store) Count(ctx context.Context, service, op, businessKey string, minAge time.Duration) (int, error) {
	var n int
	// both sides use the database clock, so host and container clock skew cannot bend the lag
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM effect WHERE service = $1 AND op = $2 AND business_key = $3
		 AND committed_at <= clock_timestamp() - make_interval(secs => $4)`,
		service, op, businessKey, minAge.Seconds()).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count effects: %w", err)
	}
	return n, nil
}
