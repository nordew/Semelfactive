package ledger

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshot_WhenTheLedgerHasRows_ReadsBothTablesAsWritten(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 28, 10, 0, 0, 123456000, time.UTC)
	held := Request{ID: "00000000-0000-4000-8000-000000000001", RunID: "r1", ReceivedAt: at, Fault: KillPre}
	done := Request{ID: "00000000-0000-4000-8000-000000000002", RunID: "r2", ReceivedAt: at.Add(time.Second), Fault: FaultNone}
	require.NoError(t, store.Receive(ctx, held))
	require.NoError(t, store.MarkBarrier(ctx, held.ID, at.Add(2*time.Second)))
	require.NoError(t, store.Receive(ctx, done))
	require.NoError(t, store.Commit(ctx, Effect{Service: "billing", Op: "charge", BusinessKey: "o1", PayloadHash: []byte{1, 2}, RequestID: done.ID}))
	require.NoError(t, store.Settle(ctx, done))

	d, err := store.Snapshot(ctx)
	require.NoError(t, err)

	require.Len(t, d.Requests, 2)
	for i := range d.Requests {
		d.Requests[i].ReceivedAt, d.Requests[i].BarrierAt = d.Requests[i].ReceivedAt.UTC(), d.Requests[i].BarrierAt.UTC()
	}
	assert.Equal(t, []RequestRow{
		{RequestID: held.ID, RunID: "r1", ReceivedAt: at, Fault: KillPre, BarrierAt: at.Add(2 * time.Second), Outcome: OutcomePending},
		{RequestID: done.ID, RunID: "r2", ReceivedAt: at.Add(time.Second), Fault: FaultNone, Outcome: OutcomeCommitted},
	}, d.Requests)
	assert.True(t, d.Requests[1].BarrierAt.IsZero(), "NULL reads as the zero time")
	require.Len(t, d.Effects, 1)
	e := d.Effects[0]
	assert.False(t, e.CommittedAt.IsZero())
	e.CommittedAt = time.Time{}
	assert.Equal(t, EffectRow{Seq: 1, Service: "billing", Op: "charge", BusinessKey: "o1", PayloadHash: []byte{1, 2}, RequestID: done.ID}, e)

	// what was read must be a dump the grader takes
	dir := t.TempDir()
	require.NoError(t, WriteDump(dir, d))
	_, err = ReadDump(dir)
	require.NoError(t, err)
}

func TestSnapshot_WhenTheLedgerIsEmpty_ReturnsNoRows(t *testing.T) {
	store, _ := newTestStore(t)

	d, err := store.Snapshot(context.Background())

	require.NoError(t, err)
	assert.Empty(t, d.Effects)
	assert.Empty(t, d.Requests)
}

func TestNow_WhenAsked_ReadsTheDatabaseClockToTheMicrosecond(t *testing.T) {
	store, pool := newTestStore(t)
	ctx := context.Background()
	var before, after time.Time
	require.NoError(t, pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&before))

	now, err := store.Now(ctx)

	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&after))
	assert.False(t, now.Before(before))
	assert.False(t, now.After(after))
	assert.Equal(t, Microsecond(now), now)
}

func TestSnapshot_WhenTheStoreIsGone_Errors(t *testing.T) {
	store, pool := newTestStore(t)
	pool.Close()

	_, err := store.Snapshot(context.Background())
	require.Error(t, err)
	_, err = store.Now(context.Background())
	require.Error(t, err)
}
