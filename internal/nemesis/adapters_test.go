package nemesis

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

// the five columns of plan 5, the Claude column's second script and LangGraph
// with a retry policy (phase 6)
var adapterColumns = []string{"langgraph", "langgraph-retry", "temporal", "claude", "claude-noretry", "pydantic", "pydantic-temporal"}

func TestAdapter_WhenNamedAsInThePlan_HasItsOwnProjectUnder200Lines(t *testing.T) {
	assert.ElementsMatch(t, adapterColumns, adapterNames())
	for _, name := range adapterColumns {
		t.Run(name, func(t *testing.T) {
			column, ok := Adapter(NewDocker(), name, 3*time.Second)
			require.True(t, ok)
			assert.Equal(t, name, column.Name())
			dir := filepath.Join(root, "adapters", column.Dir)
			for _, file := range []string{"pyproject.toml", "uv.lock", "Dockerfile"} {
				assert.FileExists(t, filepath.Join(dir, file))
			}
			agent, err := os.ReadFile(filepath.Join(dir, "agent.py"))
			require.NoError(t, err)
			assert.Less(t, strings.Count(string(agent), "\n"), 200)
		})
	}
}

func TestAdapter_WhenTheNameIsUnknown_HasNone(t *testing.T) {
	for _, name := range []string{"", "canary-perfect", "claude-", "LangGraph"} {
		_, ok := Adapter(NewDocker(), name, time.Second)

		assert.False(t, ok, "%q", name)
	}
}

// the client times out after ClientTimeout, so a fault has the same two thirds of it as for a canary
func TestAdapter_WhenStarted_GetsTheServicePathAndNothingToGradeItWith(t *testing.T) {
	stores := map[string]struct {
		checkpoints, temporal bool
		endpoints             []string
	}{
		"langgraph":         {checkpoints: true, endpoints: []string{"http://toxiproxy:4010/v1", "@toxiproxy:5432/checkpoints"}},
		"langgraph-retry":   {checkpoints: true, endpoints: []string{"http://toxiproxy:4010/v1", "@toxiproxy:5432/checkpoints"}},
		"temporal":          {temporal: true, endpoints: []string{"http://toxiproxy:4010/v1", "toxiproxy:7233"}},
		"claude":            {endpoints: []string{"http://toxiproxy:4010"}},
		"claude-noretry":    {endpoints: []string{"http://toxiproxy:4010"}},
		"pydantic":          {endpoints: []string{"http://toxiproxy:4010/v1"}},
		"pydantic-temporal": {temporal: true, endpoints: []string{"http://toxiproxy:4010/v1", "toxiproxy:7233"}},
	}
	task := tasks.Task{Name: "charge-once", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-1001", Expected: 1},
	}}
	for name, want := range stores {
		t.Run(name, func(t *testing.T) {
			column, ok := Adapter(NewDocker(), name, 3*time.Second)
			require.True(t, ok)

			env, err := column.container.Env(Slot{ServiceURL: "http://toxiproxy:8666"}, RunSpec{RunID: "r1", Task: task})

			require.NoError(t, err)
			assert.Equal(t, 2*time.Second, column.FaultWindow())
			assert.Equal(t, "r1", env["SF_RUN_ID"])
			assert.Equal(t, "task charge-once", env["SF_PROMPT"])
			assert.Equal(t, "http://toxiproxy:8666", env["SF_SERVICE_URL"])
			assert.Equal(t, "3", env["SF_CLIENT_TIMEOUT"])
			var values strings.Builder
			for _, v := range env {
				values.WriteString(v + "\n")
			}
			for _, endpoint := range want.endpoints {
				assert.Contains(t, values.String(), endpoint)
			}
			// the claim cannot come from the task definition if the runtime never sees it
			assert.NotContains(t, values.String(), "order-1001")
			assert.NotContains(t, values.String(), "expected")
			assert.Equal(t, want.checkpoints, column.Topology.Checkpoints)
			assert.Equal(t, want.temporal, column.Topology.Temporal)
			assert.Equal(t, strings.HasPrefix(name, "claude"), column.container.Confirm != nil)
		})
	}
}

func TestAdapterBuild_WhenCalled_BuildsItsOwnDirectoryAndRunsThatImage(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	var calls []string
	d := &Docker{run: func(_ context.Context, _ string, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return id + "\n", nil
	}}
	column, ok := Adapter(d, "claude-noretry", time.Second)
	require.True(t, ok)

	built, err := column.build(context.Background(), d, "root")

	require.NoError(t, err)
	assert.Equal(t, id, built.container.Image)
	assert.Equal(t, []string{
		"build -q --provenance=false -f root/adapters/claude/Dockerfile root/adapters/claude",
		"tag " + id + " sfrun-adapter-claude:aaaaaaaaaaaa",
	}, calls)
}

// the wait the Claude column's barrier adds, run on the host's python on made up transcripts
func TestTranscriptWait_WhenAToolUseHasNoResult_ReturnsAndOtherwiseGivesUp(t *testing.T) {
	const (
		prompt = `{"message":{"role":"user","content":"task charge-once"}}`
		use    = `{"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"mcp__sf__charge"}]}}`
		answer = `{"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1"}]}}`
		other  = `{"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Read"}]}}`
		torn   = `{"message":{"role":"assist`
	)
	for name, tt := range map[string]struct {
		lines []string
		held  bool
	}{
		"no transcript":        {},
		"prompt only":          {lines: []string{prompt}},
		"pending call":         {lines: []string{prompt, use}, held: true},
		"pending, torn line":   {lines: []string{use, torn}, held: true},
		"answered call":        {lines: []string{prompt, use, answer}},
		"a call of no adapter": {lines: []string{prompt, other}},
		"empty lines":          {lines: []string{"", "42", `{"message":"text"}`}},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".claude", "projects", "-work")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			if tt.lines != nil {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(strings.Join(tt.lines, "\n")), 0o600))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "python3", "-c", transcriptWait, "0.3")
			cmd.Env = append(os.Environ(), "HOME="+home)

			out, err := cmd.CombinedOutput()

			if tt.held {
				require.NoError(t, err, string(out))
				return
			}
			require.Error(t, err)
			assert.Contains(t, string(out), "no pending tool_use in the transcript")
		})
	}
}

// F8 was refused until phase 6 wired it
func TestPrepare_WhenTheColumnHasAStore_AcceptsStorePartition(t *testing.T) {
	h := &Harness{Root: root, Results: t.TempDir(), Tag: "t", Options: DefaultOptions()}
	column, ok := Adapter(NewDocker(), "langgraph", time.Second)
	require.True(t, ok)

	p, err := h.prepare(Spec{Column: column, Fault: "store_partition", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1})

	require.NoError(t, err)
	assert.Equal(t, "charge-once", p.task.Name)
}
