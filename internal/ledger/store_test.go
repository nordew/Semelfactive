package ledger

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplySchema_WhenRunAgain_KeepsData(t *testing.T) {
	ctx := context.Background()
	store, _ := newTestStore(t)
	require.NoError(t, store.Receive(ctx, Request{ID: "00000000-0000-4000-8000-000000000001", RunID: "r1",
		ReceivedAt: time.Now(), Fault: FaultNone}))
	require.NoError(t, store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1",
		PayloadHash: []byte{1}, RequestID: "00000000-0000-4000-8000-000000000001"}))
	require.NoError(t, store.ApplySchema(ctx))
	n, err := store.Count(ctx, "billing", "charge", "o1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestSettleAll_WhenRowsLeftPending_SettlesByWhatWasCommitted(t *testing.T) {
	const committed, dropped = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	ctx := context.Background()
	store, pool := newTestStore(t)
	for _, id := range []string{committed, dropped} {
		require.NoError(t, store.Receive(ctx, Request{ID: id, RunID: "r1", ReceivedAt: time.Now(), Fault: KillPost}))
	}
	require.NoError(t, store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1",
		PayloadHash: []byte{1}, RequestID: committed}))

	n, err := store.SettleAll(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)

	rows, err := pool.Query(ctx, "SELECT outcome FROM request_log ORDER BY request_id")
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"committed", "dropped"}, got)

	n, err = store.SettleAll(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestCommit_WhenInsertFails_LeavesRequestPendingToSettleAsDropped(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	ctx := context.Background()
	store, pool := newTestStore(t)
	req := Request{ID: id, RunID: "r1", ReceivedAt: time.Now(), Fault: FaultNone}
	require.NoError(t, store.Receive(ctx, req))
	// a nil payload hash breaks NOT NULL
	require.Error(t, store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1", RequestID: id}))

	outcome := func() (got string) {
		require.NoError(t, pool.QueryRow(ctx, "SELECT outcome FROM request_log").Scan(&got))
		return got
	}
	n, err := store.Count(ctx, "billing", "charge", "o1", 0)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, "pending", outcome())
	require.NoError(t, store.Settle(ctx, req))
	assert.Equal(t, "dropped", outcome())
}

// stallCommits keeps every transaction that inserts an effect open inside COMMIT
func stallCommits(t *testing.T, pool *pgxpool.Pool) (resume func()) {
	t.Helper()
	ctx := context.Background()
	var key int64
	require.NoError(t, binary.Read(rand.Reader, binary.BigEndian, &key))
	_, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION stall() RETURNS trigger LANGUAGE plpgsql AS
		  $$ BEGIN PERFORM pg_advisory_xact_lock(%d); RETURN NULL; END $$;
		CREATE CONSTRAINT TRIGGER stall AFTER INSERT ON effect
		  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION stall()`, key))
	require.NoError(t, err)
	holder, err := pool.Acquire(ctx)
	require.NoError(t, err)
	_, err = holder.Exec(ctx, "SELECT pg_advisory_lock($1)", key)
	require.NoError(t, err)
	resume = sync.OnceFunc(func() {
		_, err := holder.Exec(ctx, "SELECT pg_advisory_unlock($1)", key)
		assert.NoError(t, err)
		holder.Release()
	})
	t.Cleanup(resume)
	return resume
}

// blocked counts this test's backends that wait for a lock
func blocked(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
		WHERE application_name = current_setting('application_name') AND wait_event_type = 'Lock'`).Scan(&n))
	return n
}

func TestSettle_WhenInsertArrivesLate_RefusesIt(t *testing.T) {
	ctx := context.Background()
	store, pool := newTestStore(t)
	req := Request{ID: "00000000-0000-4000-8000-000000000001", RunID: "r1", ReceivedAt: time.Now(), Fault: FaultNone}
	require.NoError(t, store.Settle(ctx, req))
	require.Error(t, store.Receive(ctx, req))

	rows, err := pool.Query(ctx, "SELECT outcome FROM request_log")
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"dropped"}, got)
}

func TestSettle_WhenCommitStillOpen_WaitsAndSeesTheEffect(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	ctx := context.Background()
	store, pool := newTestStore(t)
	req := Request{ID: id, RunID: "r1", ReceivedAt: time.Now(), Fault: FaultNone}
	require.NoError(t, store.Receive(ctx, req))
	resume := stallCommits(t, pool)

	committed, settled := make(chan error, 1), make(chan error, 1)
	go func() {
		committed <- store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1",
			PayloadHash: []byte{1}, RequestID: id})
	}()
	require.Eventually(t, func() bool { return blocked(t, pool) == 1 }, 5*time.Second, 5*time.Millisecond)
	go func() { settled <- store.Settle(ctx, req) }()
	require.Eventually(t, func() bool { return len(settled) == 1 || blocked(t, pool) == 2 }, 5*time.Second, 5*time.Millisecond)

	resume()
	require.NoError(t, <-committed)
	require.NoError(t, <-settled)
	var outcome string
	require.NoError(t, pool.QueryRow(ctx, "SELECT outcome FROM request_log").Scan(&outcome))
	n, err := store.Count(ctx, "billing", "charge", "o1", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "committed", outcome)
}

func TestCommit_WhenRequestNotPending_WritesNoEffect(t *testing.T) {
	const settled, unknown = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	ctx := context.Background()
	store, _ := newTestStore(t)
	req := Request{ID: settled, RunID: "r1", ReceivedAt: time.Now(), Fault: FaultNone}
	require.NoError(t, store.Receive(ctx, req))
	require.NoError(t, store.Settle(ctx, req))

	for _, id := range []string{settled, unknown} {
		err := store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1",
			PayloadHash: []byte{1}, RequestID: id})
		assert.ErrorIs(t, err, ErrNotPending, id)
	}
	n, err := store.Count(ctx, "billing", "charge", "o1", 0)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestSweep_WhenSchemaHasNoOwner_DropsOnlyThat(t *testing.T) {
	ctx := context.Background()
	_, pool := newTestStore(t)
	var owned string
	require.NoError(t, pool.QueryRow(ctx, "SELECT current_schema()").Scan(&owned))
	// named like a rig schema, but nobody holds its lock
	orphan := "test_" + strings.ToLower(rand.Text())
	foreign := "keep_" + strings.ToLower(rand.Text())
	for _, s := range []string{orphan, foreign} {
		_, err := pool.Exec(ctx, "CREATE SCHEMA "+s)
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+orphan+", "+foreign+" CASCADE")
		assert.NoError(t, err)
	})

	require.NoError(t, sweep(ctx))

	rows, err := pool.Query(ctx, "SELECT nspname FROM pg_namespace WHERE nspname = ANY($1)", []string{owned, orphan, foreign})
	require.NoError(t, err)
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{owned, foreign}, left)
}
