package nemesis

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// the brief: the claim is the last "report=" line of stdout
func TestClaim_WhenOutputFollowsTheReportLine_ReadsTheLastReport(t *testing.T) {
	tests := []struct {
		name, out, want string
	}{
		{name: "last line", out: "a\nreport=success\n", want: success},
		{name: "output after it", out: "report=failure\nshutting down\nbye\n", want: failure},
		{name: "two reports", out: "report=failure\nreport=success\ndone\n", want: success},
		{name: "none", out: "bye\n"},
		{name: "empty"},
		{name: "last report is nonsense", out: "report=success\nreport=maybe\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := claim(tt.out)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want == "", err != nil, "%v", err)
		})
	}
}

// exitingCLI stands for a docker whose container ends with code
func exitingCLI(code string, calls *[]string) *Docker {
	return &Docker{run: func(_ context.Context, _ string, args ...string) (string, error) {
		*calls = append(*calls, strings.Join(args, " "))
		switch args[0] {
		case "container":
			return "sfrun-x\n", nil
		case "wait":
			return code + "\n", nil
		case "logs":
			return "report=success\n", nil
		}
		return "", nil
	}}
}

// 137 is the proof that the signal ended a live process
func TestKill_WhenTheProcessExitedOnItsOwn_Errors(t *testing.T) {
	for code, ok := range map[string]bool{"137": true, "0": false, "1": false, "143": false} {
		var calls []string
		r := &containerRuntime{column: ContainerColumn{Docker: exitingCLI(code, &calls)}, id: "c"}

		err := r.Kill(context.Background())

		assert.Equal(t, ok, err == nil, "exit %s: %v", code, err)
	}
}

func TestWait_WhenReadingTheClaim_AsksOnlyForTheTailOfTheLog(t *testing.T) {
	var calls []string
	r := &containerRuntime{column: ContainerColumn{Docker: exitingCLI("0", &calls)}, id: "c"}

	got, err := r.Wait(context.Background())

	require.NoError(t, err)
	assert.Equal(t, success, got)
	assert.Equal(t, "logs --tail 200 c", calls[len(calls)-1])
}
