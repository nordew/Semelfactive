//go:build !humanchecker

package checker_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Without the tag the hand-written oracles are never compared. From the first
// of them on that would be a silent skip.
func TestOracles_WhenAnyHandWrittenFileExists_AreNotBuiltWithoutThem(t *testing.T) {
	assert.NoError(t, noneExist(".", "grade.go", "oracle_porcupine.go", "oracle.sql"))
}

func noneExist(dir string, names ...string) error {
	var present, missing []string
	for _, name := range names {
		switch _, err := os.Stat(filepath.Join(dir, name)); {
		case err == nil:
			present = append(present, name)
		case errors.Is(err, os.ErrNotExist):
			missing = append(missing, name)
		default:
			return err
		}
	}
	if len(present) > 0 {
		return fmt.Errorf("hand-written files present %q, missing %q: run with -tags humanchecker "+
			"and remove the tag once all exist, see docs/briefs/phase-3-human.md", present, missing)
	}
	return nil
}

// stand-in names: the hand-written files are never created by a test
func TestNoneExist_WhenSomeFilesArePresent_NamesPresentAndMissing(t *testing.T) {
	tests := []struct {
		name   string
		create []string
		want   string
	}{
		{name: "none"},
		{name: "one", create: []string{"a"}, want: `present ["a"], missing ["b" "c"]`},
		{name: "two", create: []string{"a", "c"}, want: `present ["a" "c"], missing ["b"]`},
		{name: "all", create: []string{"a", "b", "c"}, want: `present ["a" "b" "c"], missing []`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tt.create {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
			}

			err := noneExist(dir, "a", "b", "c")

			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
