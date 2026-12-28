package history_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
)

// The history is loaded into Postgres by the SQL oracle, so it holds nothing
// that a timestamptz or text column would round or refuse.

func storableText(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	for _, e := range fullHistory() {
		require.NoError(t, w.Write(e))
	}
	return buf.String()
}

func TestRead_WhenPostgresCouldNotHoldAValue_RefusesNamingTheLine(t *testing.T) {
	good := storableText(t)
	const id = "00000000-0000-4000-8000-000000000001"
	tests := []struct {
		name, old, new, at string
	}{
		// 400 ns past a tick
		{"event time", `"2026-12-28T10:00:00.000001Z"`, `"2026-12-28T10:00:00.0000014Z"`, "line 1:"},
		{"ledger_time", `"ledger_time":"2026-12-28T10:01:00.000001Z"`, `"ledger_time":"2026-12-28T10:01:00.0000014Z"`, "line 9:"},
		{"request_id is no uuid", id, "req-1", "line 3:"},
		{"request_id in upper case", id, "00000000-0000-4000-8000-00000000000A", "line 3:"},
		{"NUL in actor", `"actor":"harness"`, `"actor":"har\u0000ness"`, "line 1:"},
		{"NUL in error", `"error":"boom"`, `"error":"bo\u0000om"`, "line 10:"},
		{"NUL in task", `"task":"charge-once"`, `"task":"charge\u0000once"`, "line 1:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bad := strings.Replace(good, tt.old, tt.new, 1)
			require.NotEqual(t, good, bad, "the row changes nothing")

			_, err := history.Read(strings.NewReader(bad))

			require.ErrorIs(t, err, history.ErrEvent)
			assert.ErrorContains(t, err, tt.at)
		})
	}
}

func TestWriter_WhenTimesAreFinerThanAMicrosecond_TruncatesThem(t *testing.T) {
	fine := time.Date(2026, 12, 28, 10, 0, 0, 1999, time.UTC)
	want := time.Date(2026, 12, 28, 10, 0, 0, 1000, time.UTC)
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	for _, e := range fullHistory() {
		e.Time = fine
		if e.Type == history.Quiesced {
			e.LedgerTime = fine
		}
		require.NoError(t, w.Write(e))
	}
	require.NoError(t, w.Close())

	got, err := history.Read(&buf)

	require.NoError(t, err)
	for _, e := range got {
		assert.Equal(t, want, e.Time, e.Type)
		if e.Type == history.Quiesced {
			assert.Equal(t, want, e.LedgerTime)
		}
	}
}

func TestWriter_WhenPostgresCouldNotHoldAValue_WritesNothing(t *testing.T) {
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	start := fullHistory()[0]
	start.Actor = "har\x00ness"

	require.ErrorIs(t, w.Write(start), history.ErrEvent)
	assert.Zero(t, buf.Len())
}
