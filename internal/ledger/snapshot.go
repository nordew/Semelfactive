package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Snapshot reads both tables as one instant saw them, so that a commit cannot
// land between the two reads and tear the dump.
func (s *Store) Snapshot(ctx context.Context) (Dump, error) {
	var d Dump
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT request_id::text, run_id, received_at, fault, barrier_at, released_at, outcome
			 FROM request_log ORDER BY received_at, request_id`)
		if err != nil {
			return err
		}
		d.Requests, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (RequestRow, error) {
			var r RequestRow
			var barrier, released *time.Time
			err := row.Scan(&r.RequestID, &r.RunID, &r.ReceivedAt, &r.Fault, &barrier, &released, &r.Outcome)
			if barrier != nil {
				r.BarrierAt = *barrier
			}
			if released != nil {
				r.ReleasedAt = *released
			}
			return r, err
		})
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx,
			`SELECT seq, service, op, business_key, payload_hash, request_id::text, COALESCE(trace_id, ''), committed_at
			 FROM effect ORDER BY seq`)
		if err != nil {
			return err
		}
		d.Effects, err = pgx.CollectRows(rows, pgx.RowToStructByPos[EffectRow])
		return err
	})
	if err != nil {
		return Dump{}, fmt.Errorf("snapshot ledger: %w", err)
	}
	return d, nil
}

// Now is the database's clock, the one effect.committed_at is stamped with.
func (s *Store) Now(ctx context.Context) (time.Time, error) {
	var now time.Time
	if err := s.pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read ledger clock: %w", err)
	}
	return now, nil
}
