package history_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/history"
)

// A harness error is what makes a run INVALID. A run_end that cannot be written
// leaves a run that cannot be read, so Error is the one field the Writer repairs
// instead of refusing.

func TestWriter_WhenTheHarnessErrorHoldsAnyText_WritesARunEndThatReadsBack(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"plain", "docker kill: no such container", "docker kill: no such container"},
		{"NUL alone", "\x00", "\ufffd"},
		{"NULs inside", "a\x00\x00b\x00", "a\ufffd\ufffdb\ufffd"},
		// the reader takes these, so they stay
		{"other control characters", "a\nb\tc\r\x1b[0m\x7f\u0085", "a\nb\tc\r\x1b[0m\x7f\u0085"},
		{"one bad byte", "a\xffb", "a\ufffdb"},
		// one mark for each byte that is no UTF-8
		{"a run of bad bytes", "\xff\xfe\x80", "\ufffd\ufffd\ufffd"},
		{"a cut rune", "ok\xe2\x82", "ok\ufffd\ufffd"},
		{"a replacement mark already there", "\ufffd", "\ufffd"},
		{"NUL next to a bad byte", "\x00\xff", "\ufffd\ufffd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end := fullHistory()[0], fullHistory()[len(planEvents)-1]
			end.Seq, end.Error = 2, tt.in
			var buf bytes.Buffer
			w := history.NewWriter(&buf)
			require.NoError(t, w.Write(start))

			require.NoError(t, w.Write(end))
			require.NoError(t, w.Close())
			got, err := history.Read(&buf)

			require.NoError(t, err)
			require.Len(t, got, 2)
			assert.Equal(t, history.RunEnd, got[1].Type)
			assert.Equal(t, tt.want, got[1].Error)
		})
	}
}

// only Error is repaired
func TestWriter_WhenAnotherFieldHoldsNUL_StillRefuses(t *testing.T) {
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	start := fullHistory()[0]
	require.NoError(t, w.Write(start))
	end := fullHistory()[len(planEvents)-1]
	end.Seq, end.Actor = 2, "har\x00ness"
	before := buf.Len()

	require.ErrorIs(t, w.Write(end), history.ErrEvent)
	assert.Equal(t, before, buf.Len())
}
