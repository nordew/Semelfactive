//go:build !humanchecker

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRun_WhenBuiltWithoutTheHandWrittenChecker_RefusesToGrade(t *testing.T) {
	for _, command := range []string{"grade", "rescore"} {
		err := run([]string{command, t.TempDir()})

		assert.EqualError(t, err, "the hand-written checker is not present: build with -tags humanchecker")
	}
}
