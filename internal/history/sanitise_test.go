package history_test

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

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

// cutMark is what a cut Error ends with
const cutMark = " [cut]"

// writeEnd writes a two line history whose run_end has harnessError, and reads
// it back. It returns the Error read and the length of the run_end line.
func writeEnd(t *testing.T, harnessError string) (string, int) {
	t.Helper()
	var buf bytes.Buffer
	w := history.NewWriter(&buf)
	require.NoError(t, w.Write(startEvent()))
	before := buf.Len()
	end := event(history.RunEnd, 2)
	end.Error = harnessError

	require.NoError(t, w.Write(end))
	require.NoError(t, w.Close())
	length := buf.Len() - before
	got, err := history.Read(&buf)

	require.NoError(t, err)
	require.Len(t, got, 2)
	return got[1].Error, length
}

func startEvent() history.Event {
	e := event(history.RunStart, 1)
	e.Task, e.TaskHash, e.Fault = "charge-once", "abc", "none"
	return e
}

func TestWriter_WhenTheHarnessErrorIsOverTheLineCap_CutsItToFit(t *testing.T) {
	tests := []struct {
		name, in string
		// widest is the most bytes one rune of in takes on the line, so that
		// no more than widest-1 bytes of the line can be left unused
		widest int
	}{
		{"1 MiB", strings.Repeat("x", 1<<20), 1},
		// JSON writes each as six bytes
		{"1 MiB that grows when encoded", strings.Repeat("\x01", 1<<20), 6},
		// three bytes a rune, so two of these three have the cap inside a rune
		{"cut inside a rune, shift 0", strings.Repeat("\u20ac", lineCap), 3},
		{"cut inside a rune, shift 1", "x" + strings.Repeat("\u20ac", lineCap), 3},
		{"cut inside a rune, shift 2", "xx" + strings.Repeat("\u20ac", lineCap), 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, length := writeEnd(t, tt.in)

			kept, marked := strings.CutSuffix(got, cutMark)
			require.True(t, marked, "no cut mark")
			assert.True(t, strings.HasPrefix(tt.in, kept), "not a prefix of the input")
			assert.True(t, utf8.ValidString(kept))
			assert.LessOrEqual(t, length, lineCap)
			assert.Greater(t, length, lineCap-tt.widest, "cut more than needed")
		})
	}
}

func TestWriter_WhenTheHarnessErrorJustFitsTheLine(t *testing.T) {
	end := event(history.RunEnd, 2)
	jsonLine(t, &end, &end.Error, lineCap)
	largest := end.Error

	t.Run("largest that fits is unchanged", func(t *testing.T) {
		got, length := writeEnd(t, largest)

		assert.True(t, got == largest, "changed: %d bytes, want %d", len(got), len(largest))
		assert.Equal(t, lineCap, length)
	})
	t.Run("one byte more is cut", func(t *testing.T) {
		got, length := writeEnd(t, largest+"x")

		assert.True(t, got == largest[:len(largest)-len(cutMark)]+cutMark, "got %d bytes", len(got))
		assert.Equal(t, lineCap, length)
	})
}
