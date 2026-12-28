package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// the caps, spelled out so that a changed one shows
const (
	lineCap = 65536
	fileCap = 16777216
)

// requestLine is a dropped request as a line of exactly size bytes, the newline
// included
func requestLine(t *testing.T, id, size int) string {
	t.Helper()
	r := RequestRow{
		RequestID: fmt.Sprintf("00000000-0000-4000-8000-%012d", id), RunID: "x", Fault: FaultNone,
		ReceivedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Outcome: OutcomeDropped,
	}
	short, err := json.Marshal(r)
	require.NoError(t, err)
	r.RunID = strings.Repeat("x", size-len(short))
	long, err := json.Marshal(r)
	require.NoError(t, err)
	require.Len(t, long, size-1)
	return string(long) + "\n"
}

func requestsOfSize(t *testing.T, size int) string {
	t.Helper()
	var b strings.Builder
	id := 1
	for ; size-b.Len() > lineCap; id++ {
		b.WriteString(requestLine(t, id, lineCap/2))
	}
	b.WriteString(requestLine(t, id, size-b.Len()))
	return b.String()
}

func dumpDir(t *testing.T, requests, effects string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, RequestsFile), []byte(requests), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, EffectsFile), []byte(effects), 0o600))
	return dir
}

func TestReadDump_WhenAFileIsNotARegularFile_Refuses(t *testing.T) {
	for _, name := range []string{RequestsFile, EffectsFile} {
		t.Run(name, func(t *testing.T) {
			dir := dumpDir(t, "", "")
			path := filepath.Join(dir, name)
			target := filepath.Join(t.TempDir(), "elsewhere")
			require.NoError(t, os.Rename(path, target))
			require.NoError(t, os.Symlink(target, path))

			_, err := ReadDump(dir)

			require.ErrorIs(t, err, ErrNotRegular)
			assert.ErrorContains(t, err, name)
		})
	}
}

func TestReadDump_WhenTheSizeIsAtOrOverACap(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"line at the cap", requestLine(t, 1, lineCap), nil},
		{"line one over the cap", requestLine(t, 1, lineCap+1), ErrLineTooLong},
		{"file at the cap", requestsOfSize(t, fileCap), nil},
		{"file one over the cap", requestsOfSize(t, fileCap+1), ErrFileTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ReadDump(dumpDir(t, tc.body, ""))

			if tc.want == nil {
				require.NoError(t, err)
				assert.Len(t, d.Requests, strings.Count(tc.body, "\n"))
				return
			}
			require.ErrorIs(t, err, tc.want)
			assert.ErrorContains(t, err, RequestsFile)
		})
	}
}

func TestReadDump_WhenAKeyIsRepeatedOrMisspelled_Refuses(t *testing.T) {
	request := `{"request_id":"00000000-0000-4000-8000-00000000000a","run_id":"r1","received_at":"2026-12-01T00:00:00Z","fault":"none","outcome":"committed"}` + "\n"
	effect := `{"seq":1,"service":"billing","op":"charge","business_key":"k","payload_hash":"aGk=","request_id":"00000000-0000-4000-8000-00000000000a","committed_at":"2026-12-01T00:00:00Z"}` + "\n"
	_, err := ReadDump(dumpDir(t, request, effect))
	require.NoError(t, err)

	for _, tc := range []struct{ name, requests, effects string }{
		{"request, two spellings", strings.Replace(request, `"run_id":"r1"`, `"run_id":"r1","RUN_ID":"r2"`, 1), effect},
		{"request, repeated", strings.Replace(request, `"fault":"none"`, `"fault":"kill_post","fault":"none"`, 1), effect},
		{"request, other case", strings.Replace(request, `"outcome"`, `"Outcome"`, 1), effect},
		{"effect, repeated", request, strings.Replace(effect, `"seq":1`, `"seq":2,"seq":1`, 1)},
		{"effect, other case", request, strings.Replace(effect, `"service"`, `"Service"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadDump(dumpDir(t, tc.requests, tc.effects))

			require.ErrorIs(t, err, ErrKey)
			require.ErrorIs(t, err, ErrDump)
		})
	}
}
