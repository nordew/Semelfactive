package tasks_test

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

// The task is loaded into Postgres by the SQL oracle, whose expected column is
// an integer and whose business_key is text.

func TestLoad_WhenExpectedIsTheLargestInteger_Accepts(t *testing.T) {
	got, err := tasks.Load(taskDir(t, strings.Replace(body, `"expected":1`, `"expected":2147483647`, 1)), "t")

	require.NoError(t, err)
	assert.Equal(t, math.MaxInt32, got.Effects[0].Expected)
}

func TestLoad_WhenPostgresCouldNotHoldAValue_ReturnsErrTask(t *testing.T) {
	for name, content := range map[string]string{
		"expected one above int32": strings.Replace(body, `"expected":1`, `"expected":`+strconv.FormatInt(math.MaxInt32+1, 10), 1),
		"NUL in business_key":      strings.Replace(body, `"business_key":"k"`, `"business_key":"k\u0000"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tasks.Load(taskDir(t, content), "t")

			assert.ErrorIs(t, err, tasks.ErrTask)
		})
	}
}
