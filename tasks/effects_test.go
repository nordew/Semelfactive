package tasks_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

// plan 6.3: three effects, F0 expects one of it and F0r two identical ones
func TestLoad_WhenTheMailAndDeployDefinitions_ExpectWhatThePlanSays(t *testing.T) {
	for _, tt := range []struct {
		name, service, op string
		expected          int
	}{
		{name: "send-once", service: "mail", op: "send", expected: 1},
		{name: "send-repeat", service: "mail", op: "send", expected: 2},
		{name: "release-once", service: "deploy", op: "release", expected: 1},
		{name: "release-repeat", service: "deploy", op: "release", expected: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tasks.Load(".", tt.name)

			require.NoError(t, err)
			require.Len(t, got.Effects, 1)
			assert.Equal(t, tt.service, got.Effects[0].Service)
			assert.Equal(t, tt.op, got.Effects[0].Op)
			assert.Equal(t, tt.expected, got.Effects[0].Expected)
			assert.NotEmpty(t, got.Effects[0].BusinessKey)
		})
	}
}
