package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/baseline"
	"github.com/nordew/semelfactive/internal/nemesis"
)

func TestCheckBinary_WhenItIsNotBuiltFromHead_Refuses(t *testing.T) {
	const head = "39609324309a3b27e5edc3047547c1a8e43b3dcb"
	built := func(pairs ...string) *debug.BuildInfo {
		info := &debug.BuildInfo{}
		for i := 0; i < len(pairs); i += 2 {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: pairs[i], Value: pairs[i+1]})
		}
		return info
	}
	for name, tt := range map[string]struct {
		info *debug.BuildInfo
		ok   bool
		want error
	}{
		"matching":         {built("vcs.revision", head, "vcs.modified", "false"), true, nil},
		"modified":         {built("vcs.revision", head, "vcs.modified", "true"), true, errBinary},
		"no modified":      {built("vcs.revision", head), true, errBinary},
		"no revision":      {built("vcs.modified", "false"), true, errBinary},
		"other revision":   {built("vcs.revision", "0123456789012345678901234567890123456789", "vcs.modified", "false"), true, errBinary},
		"go run, no stamp": {built(), true, errBinary},
		"no build info":    {nil, false, errBinary},
	} {
		err := checkBinary(tt.info, tt.ok, head)

		require.ErrorIs(t, err, tt.want, name)
	}
}

// a test binary carries no VCS stamp, so a baseline tag is refused even on a
// clean tagged tree
func TestBaseline_WhenTheBinaryIsNotStamped_StartsNoBaseline(t *testing.T) {
	root := t.TempDir()
	body, err := os.ReadFile("../../" + baseline.File)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, baseline.File), body, 0o600))
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "p"}, {"tag", "prereg-v1"}} {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		require.NoError(t, cmd.Run(), args)
	}
	results := filepath.Join(t.TempDir(), "results")

	_, err = sf(nil, "baseline", "--root", root, "--results", results)

	require.ErrorIs(t, err, errBinary)
	assert.NoDirExists(t, filepath.Join(results, "baseline-v1"))
}

// fakeDocker puts a docker on the PATH that logs its calls, builds and pulls,
// knows every image not listed in gone, and can start no stack
func fakeDocker(t *testing.T) (log, gone string) {
	t.Helper()
	dir := t.TempDir()
	log, gone = filepath.Join(dir, "log"), filepath.Join(dir, "gone")
	script := `#!/bin/sh
echo "$*" >> '` + log + `'
case "$1" in
build) echo sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ;;
image)
	for id; do :; done
	if grep -qxF -- "$id" '` + gone + `' 2>/dev/null; then echo "Error: No such image: $id" >&2; exit 1; fi
	case "$id" in sha256:*) echo "$id" ;; *) echo "sha256:of-$id" ;; esac ;;
compose) case "$*" in *" up "*) exit 1 ;; esac ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log, gone
}

func TestBaseline_WhenStartedAgain_BuildsNothingAndRefusesALostImage(t *testing.T) {
	log, gone := fakeDocker(t)
	results := t.TempDir()
	args := []string{"baseline", "--root", "../..", "--results", results, "--unsafe-test", "--tag", "smoke", "--n", "1",
		"--columns", "canary-perfect,langgraph", "--faults", "none,kill_pre", "--effects", "charge"}
	calls := func(verb string) int {
		body, err := os.ReadFile(log)
		require.NoError(t, err)
		return len(regexpFor(verb).FindAll(body, -1))
	}

	_, err := sf(nil, args...)
	require.Error(t, err) // no stack comes up
	// the double, the tools and the adapter once, whatever the number of cells,
	// and the four images of the stack file
	assert.Equal(t, 3, calls("build"))
	assert.Equal(t, 4, calls("pull"))
	assert.Equal(t, 2, calls("compose .* up"))

	require.NoError(t, os.Truncate(log, 0))
	_, err = sf(nil, args...)
	require.Error(t, err)
	assert.Zero(t, calls("build"))
	assert.Zero(t, calls("pull"))
	assert.Positive(t, calls("compose .* up"))

	require.NoError(t, os.WriteFile(gone, []byte("sha256:of-postgres:19.0\n"), 0o600))
	require.NoError(t, os.Truncate(log, 0))
	_, err = sf(nil, args...)
	require.ErrorIs(t, err, nemesis.ErrImageGone)
	assert.Zero(t, calls("build"))
	assert.Zero(t, calls("pull"))
	assert.Zero(t, calls("compose"))
}

// regexpFor matches a logged docker call by how it starts
func regexpFor(verb string) *regexp.Regexp { return regexp.MustCompile(`(?m)^` + verb + ` `) }
