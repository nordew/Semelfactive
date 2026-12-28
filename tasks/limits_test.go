package tasks_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

const (
	taskCap = 65536
	body    = `{"name":"t","effects":[{"service":"billing","op":"charge","business_key":"k","expected":1}]}`
)

func taskDir(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "t.json"), []byte(content), 0o600))
	return dir
}

func TestLoad_WhenTheFileIsASymlink_Refuses(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(taskDir(t, body), "t.json"), filepath.Join(dir, "t.json")))

	_, err := tasks.Load(dir, "t")

	require.ErrorIs(t, err, ledger.ErrNotRegular)
}

func TestLoad_WhenTheSizeIsAtOrOverTheCap(t *testing.T) {
	pad := func(size int) string { return body + strings.Repeat(" ", size-len(body)) }

	got, err := tasks.Load(taskDir(t, pad(taskCap)), "t")
	require.NoError(t, err)
	assert.Equal(t, "k", got.Effects[0].BusinessKey)

	_, err = tasks.Load(taskDir(t, pad(taskCap+1)), "t")
	require.ErrorIs(t, err, ledger.ErrFileTooLarge)
}

func TestLoad_WhenAKeyIsRepeatedOrMisspelled_ReturnsErrTask(t *testing.T) {
	for name, content := range map[string]string{
		"nested repeated":   strings.Replace(body, `"expected":1`, `"expected":1,"expected":2`, 1),
		"nested other case": strings.Replace(body, `"expected":1`, `"expected":1,"Expected":2`, 1),
		"top other case":    strings.Replace(body, `"name"`, `"Name"`, 1),
		"top repeated":      strings.Replace(body, `"name":"t"`, `"name":"u","name":"t"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tasks.Load(taskDir(t, content), "t")

			require.ErrorIs(t, err, ledger.ErrKey)
			require.ErrorIs(t, err, tasks.ErrTask)
		})
	}
}
