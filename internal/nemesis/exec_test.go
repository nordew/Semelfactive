package nemesis

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shim puts a script named docker first in PATH
func shim(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script+"\n"), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestExecDocker_WhenTheOutputIsHuge_KeepsOnlyItsEnd(t *testing.T) {
	const limit = 1 << 20
	shim(t, `head -c 3000000 /dev/zero | tr '\0' x; printf END`)

	out, err := execDocker(context.Background(), "", "logs")

	require.NoError(t, err)
	assert.Len(t, out, limit)
	assert.True(t, strings.HasSuffix(out, "xEND"))
}

// a second Ctrl-C goes to the terminal's process group, which must not reach a
// compose down
func TestExecDocker_WhenItStartsAChild_GivesItItsOwnProcessGroup(t *testing.T) {
	shim(t, `echo $$; ps -o pgid= -p $$`)

	out, err := execDocker(context.Background(), "", "version")

	require.NoError(t, err)
	fields := strings.Fields(out)
	require.Len(t, fields, 2)
	assert.Equal(t, fields[0], fields[1], "the child leads its own group")
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), fields[1])
}

func TestExecDocker_WhenTheContextEnds_StopsTheChild(t *testing.T) {
	shim(t, `exec sleep 30`)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()

	_, err := execDocker(ctx, "", "up")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(started), 5*time.Second)
}
