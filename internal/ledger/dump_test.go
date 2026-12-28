package ledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sampleDump() Dump {
	at := time.Date(2026, 12, 28, 10, 0, 0, 1000, time.UTC)
	return Dump{
		Effects: []EffectRow{{
			Seq: 7, Service: "billing", Op: "charge", BusinessKey: "order-1", PayloadHash: []byte{1, 2},
			RequestID: "00000000-0000-4000-8000-000000000001", TraceID: "abc", CommittedAt: at,
		}},
		Requests: []RequestRow{
			{
				RequestID: "00000000-0000-4000-8000-000000000001", RunID: "r1", ReceivedAt: at, Fault: KillPost,
				BarrierAt: at.Add(time.Second), ReleasedAt: at.Add(2 * time.Second), Outcome: OutcomeCommitted,
			},
			{RequestID: "00000000-0000-4000-8000-000000000002", RunID: "r1", ReceivedAt: at, Fault: FaultNone, Outcome: OutcomePending},
		},
	}
}

func TestDump_WhenWrittenAndRead_RoundTrips(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, WriteDump(dir, sampleDump()))

	got, err := ReadDump(dir)

	require.NoError(t, err)
	assert.Equal(t, sampleDump(), got)
}

func TestDump_WhenNothingWasCommitted_RoundTripsEmpty(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, WriteDump(dir, Dump{}))

	got, err := ReadDump(dir)

	require.NoError(t, err)
	assert.Equal(t, Dump{}, got)
}

func TestReadDump_WhenAFileIsMissing_ReturnsNotExist(t *testing.T) {
	for _, name := range []string{EffectsFile, RequestsFile} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, WriteDump(dir, sampleDump()))
			require.NoError(t, os.Remove(filepath.Join(dir, name)))

			_, err := ReadDump(dir)

			assert.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestReadDump_WhenARowIsBad_NamesFileAndLine(t *testing.T) {
	const (
		request = `{"request_id":"00000000-0000-4000-8000-00000000000a","run_id":"r1","received_at":"2026-12-28T10:00:00Z","fault":"none","outcome":"committed"}`
		effect  = `{"seq":1,"service":"billing","op":"charge","business_key":"k","payload_hash":"AQ==","request_id":"00000000-0000-4000-8000-00000000000a","committed_at":"2026-12-28T10:00:00Z"}`
	)
	tests := []struct {
		name              string
		effects, requests string
		at                string
	}{
		{name: "truncated effect", effects: effect, requests: request + "\n", at: "effects.jsonl line 1:"},
		{name: "truncated request", requests: request, at: "requests.jsonl line 1:"},
		{name: "not json", requests: request + "\nnope\n", at: "requests.jsonl line 2:"},
		{name: "unknown field", requests: `{"nope":1}` + "\n", at: "requests.jsonl line 1:"},
		{name: "unknown outcome", requests: `{"request_id":"00000000-0000-4000-8000-00000000000a","run_id":"r1","received_at":"2026-12-28T10:00:00Z","fault":"none","outcome":"maybe"}` + "\n", at: "requests.jsonl line 1:"},
		{name: "request without run", requests: `{"request_id":"00000000-0000-4000-8000-00000000000a","received_at":"2026-12-28T10:00:00Z","fault":"none","outcome":"dropped"}` + "\n", at: "requests.jsonl line 1:"},
		{name: "request twice", requests: request + "\n" + request + "\n", at: "requests.jsonl line 2:"},
		{name: "effect twice", effects: effect + "\n" + effect + "\n", requests: request + "\n", at: "effects.jsonl line 2:"},
		{name: "effect without key", effects: `{"seq":1,"service":"billing","op":"charge","request_id":"00000000-0000-4000-8000-00000000000a","committed_at":"2026-12-28T10:00:00Z"}` + "\n", requests: request + "\n", at: "effects.jsonl line 1:"},
		{name: "effect of a request that is not dumped", effects: effect + "\n", at: "effects.jsonl line 1:"},
		{name: "committed request without effect", requests: request + "\n", at: "requests.jsonl line 1:"},
		{
			name: "dropped request with an effect", effects: effect + "\n",
			requests: strings.Replace(request, "committed", "dropped", 1) + "\n", at: "effects.jsonl line 1:",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, EffectsFile), []byte(tt.effects), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, RequestsFile), []byte(tt.requests), 0o600))

			_, err := ReadDump(dir)

			require.ErrorIs(t, err, ErrDump)
			assert.Contains(t, err.Error(), tt.at)
		})
	}
}

// a request held after its commit is pending and already has its effect
func TestReadDump_WhenAPendingRequestHasAnEffectOrNone_Accepts(t *testing.T) {
	d := sampleDump()
	d.Requests[0].Outcome = OutcomePending
	dir := t.TempDir()
	require.NoError(t, WriteDump(dir, d))

	got, err := ReadDump(dir)

	require.NoError(t, err)
	assert.Equal(t, d, got)
}
