package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/nemesis"
)

// the canaries and the columns of plan 5, with the Claude column's second script
func TestColumnByName_WhenTheColumnIsRegistered_ReturnsIt(t *testing.T) {
	for _, name := range []string{
		"canary-perfect", "canary-blind-retry", "canary-give-up",
		"langgraph", "temporal", "claude", "claude-noretry", "pydantic", "pydantic-temporal",
	} {
		column, err := columnByName(nemesis.NewDocker(), name, time.Second)

		require.NoError(t, err, name)
		assert.Equal(t, name, column.Name())
	}
}

func TestColumnByName_WhenTheColumnIsUnknown_ReturnsErrColumn(t *testing.T) {
	for _, name := range []string{"", "restate", "claude-", "Temporal"} {
		column, err := columnByName(nemesis.NewDocker(), name, time.Second)

		require.ErrorIs(t, err, errColumn, "%q", name)
		assert.Nil(t, column)
	}
}
