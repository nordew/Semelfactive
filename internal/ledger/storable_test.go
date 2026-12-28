package ledger

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The dump is loaded into Postgres by the SQL oracle, so it holds nothing that a
// timestamptz, uuid or text column would round, respell or refuse.

const (
	uuidA = "00000000-0000-4000-8000-00000000000a"
	// one tick of timestamptz
	tick = `"2026-12-28T10:00:00.000001Z"`
)

func storableLines() (request, effect string) {
	request = `{"request_id":"` + uuidA + `","run_id":"r1","received_at":` + tick + `,"fault":"kill_post",` +
		`"barrier_at":` + tick + `,"released_at":` + tick + `,"outcome":"committed"}` + "\n"
	effect = `{"seq":1,"service":"billing","op":"charge","business_key":"k","payload_hash":"AQ==","request_id":"` + uuidA +
		`","trace_id":"abc","committed_at":` + tick + `}` + "\n"
	return request, effect
}

func TestReadDump_WhenEveryValueIsAtTheLimitOfPostgres_Accepts(t *testing.T) {
	request, effect := storableLines()

	d, err := ReadDump(dumpDir(t, request, effect))

	require.NoError(t, err)
	require.Len(t, d.Effects, 1)
	assert.Equal(t, 1000, d.Effects[0].CommittedAt.Nanosecond())
}

func TestReadDump_WhenPostgresCouldNotHoldAValue_RefusesNamingTheLine(t *testing.T) {
	request, effect := storableLines()
	// 400 ns past a tick: the column would round it onto the tick
	const fine = `"2026-12-28T10:00:00.0000014Z"`
	inRequest := func(old, new string) [2]string { return [2]string{strings.Replace(request, old, new, 1), effect} }
	inEffect := func(old, new string) [2]string { return [2]string{request, strings.Replace(effect, old, new, 1)} }
	both := func(id string) [2]string {
		return [2]string{strings.Replace(request, uuidA, id, 1), strings.Replace(effect, uuidA, id, 1)}
	}
	tests := []struct {
		name  string
		lines [2]string
		at    string
	}{
		{"received_at", inRequest(`"received_at":`+tick, `"received_at":`+fine), RequestsFile},
		{"barrier_at", inRequest(`"barrier_at":`+tick, `"barrier_at":`+fine), RequestsFile},
		{"released_at", inRequest(`"released_at":`+tick, `"released_at":`+fine), RequestsFile},
		{"committed_at", inEffect(tick, fine), EffectsFile},
		{"request_id is no uuid", both("req-1"), RequestsFile},
		{"request_id in upper case", both(strings.ToUpper(uuidA)), RequestsFile},
		{"request_id without hyphens", both(strings.ReplaceAll(uuidA, "-", "")), RequestsFile},
		{"request_id in braces", both("{" + uuidA + "}"), RequestsFile},
		{"request_id one digit short", both(uuidA[:35]), RequestsFile},
		{"request_id one digit long", both(uuidA + "0"), RequestsFile},
		{"NUL in run_id", inRequest(`"r1"`, `"r\u00001"`), RequestsFile},
		{"NUL in fault", inRequest(`"kill_post"`, `"kill\u0000post"`), RequestsFile},
		{"NUL in service", inEffect(`"billing"`, `"billing\u0000"`), EffectsFile},
		{"NUL in op", inEffect(`"charge"`, `"charge\u0000"`), EffectsFile},
		{"NUL in business_key", inEffect(`"k"`, `"k\u0000"`), EffectsFile},
		{"NUL in trace_id", inEffect(`"abc"`, `"a\u0000c"`), EffectsFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NotEqual(t, [2]string{request, effect}, tt.lines, "the row changes nothing")

			_, err := ReadDump(dumpDir(t, tt.lines[0], tt.lines[1]))

			require.ErrorIs(t, err, ErrDump)
			assert.ErrorContains(t, err, tt.at+" line 1:")
		})
	}
}

func TestWriteDump_WhenTimesAreFinerThanAMicrosecond_TruncatesThemAndKeepsTheCallersRows(t *testing.T) {
	fine := time.Date(2026, 12, 28, 10, 0, 0, 1999, time.UTC)
	d := sampleDump()
	d.Requests[0].ReceivedAt, d.Requests[0].BarrierAt, d.Requests[0].ReleasedAt = fine, fine, fine
	d.Effects[0].CommittedAt = fine
	dir := t.TempDir()

	require.NoError(t, WriteDump(dir, d))
	got, err := ReadDump(dir)

	require.NoError(t, err)
	want := time.Date(2026, 12, 28, 10, 0, 0, 1000, time.UTC)
	for name, at := range map[string]time.Time{
		"received_at": got.Requests[0].ReceivedAt, "barrier_at": got.Requests[0].BarrierAt,
		"released_at": got.Requests[0].ReleasedAt, "committed_at": got.Effects[0].CommittedAt,
	} {
		assert.Equal(t, want, at, name)
	}
	assert.Equal(t, fine, d.Requests[0].ReceivedAt)
	assert.Equal(t, fine, d.Effects[0].CommittedAt)
}

// the dump reader takes only this spelling, which is also what the column prints
func TestNewRequestID_WhenDrawn_IsACanonicalLowercaseUUID(t *testing.T) {
	canonical := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for range 1000 {
		require.Regexp(t, canonical, newRequestID())
	}
}
