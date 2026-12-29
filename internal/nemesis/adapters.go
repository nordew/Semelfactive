package nemesis

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// What a runtime reaches besides the service path, each through toxiproxy.
const (
	modelURL      = "http://toxiproxy:4010"
	checkpointDSN = "postgres://sf:sf-local-only@toxiproxy:5432/checkpoints"
	temporalAddr  = "toxiproxy:7233"
)

// where an adapter lies, and the start of its image's repository
const (
	adaptersDir       = "adapters"
	adapterRepository = "sfrun-adapter-"
)

// the adapters' own tool timeouts: temporal states one, pydantic-temporal keeps
// the library's
const (
	temporalCallTimeout = 8 * time.Second
	pydanticCallTimeout = time.Minute
)

// AdapterColumn is a column whose runtime is one of the adapter containers.
type AdapterColumn struct {
	container ContainerColumn
	// Dir is the adapter's directory under adapters.
	Dir string
	// Topology is what its slot holds besides the service path. The script is
	// added per task.
	Topology Topology
	// script is what the scripted model does with a task in this column
	script func(tasks.Task) string
}

// Name is the column's name in histories and the matrix.
func (c AdapterColumn) Name() string { return c.container.Name() }

// FaultWindow is how long after the barrier a fault may still land.
func (c AdapterColumn) FaultWindow() time.Duration { return c.container.FaultWindow() }

// Recovery is what F8 to F10 can do to the column.
func (c AdapterColumn) Recovery() Recovery { return c.container.Recovery() }

// Start starts the adapter's container.
func (c AdapterColumn) Start(ctx context.Context, slot Slot, run RunSpec) (Runtime, error) {
	return c.container.Start(ctx, slot, run)
}

type adapter struct {
	name, dir  string
	topology   Topology
	env        map[string]string
	script     func(tasks.Task) string
	transcript bool
	recovery   Recovery
}

func adapters() []adapter {
	openAI := func(extra ...map[string]string) map[string]string {
		env := map[string]string{"OPENAI_BASE_URL": modelURL + "/v1", "OPENAI_API_KEY": "dummy"}
		for _, m := range extra {
			maps.Copy(env, m)
		}
		return env
	}
	// both print on start, and the update check has no route out
	quiet := map[string]string{"PYDANTIC_AI_NO_BANNER": "1", "PYDANTIC_AI_NO_VERSION_CHECK": "1"}
	temporal := map[string]string{"SF_TEMPORAL_ADDR": temporalAddr}
	claude := adapter{
		name: "claude", dir: "claude", transcript: true,
		recovery: Recovery{DiskState: true, NotApplicable: map[string]string{
			StorePartition: "no network store, the session transcript is on the runtime's own disk",
		}},
		script: func(t tasks.Task) string { return claudeScript(t, true) },
		env: map[string]string{
			"ANTHROPIC_BASE_URL": modelURL, "ANTHROPIC_API_KEY": "sk-ant-dummy",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		},
	}
	noRetry := claude
	noRetry.name, noRetry.script = "claude-noretry", func(t tasks.Task) string { return claudeScript(t, false) }
	langgraph := adapter{
		name: "langgraph", dir: "langgraph", script: script, topology: Topology{Checkpoints: true},
		env:      openAI(map[string]string{"SF_CHECKPOINT_DSN": checkpointDSN}),
		recovery: Recovery{Store: checkpointsService},
	}
	// plan 5 assumed a default node retry, which langgraph does not have
	retry := langgraph
	retry.name = "langgraph-retry"
	retry.env = openAI(map[string]string{"SF_CHECKPOINT_DSN": checkpointDSN, "SF_RETRY_POLICY": "default"})
	return []adapter{
		langgraph,
		retry,
		{name: "temporal", dir: "temporal", script: script, topology: Topology{Temporal: true},
			env:      openAI(temporal, map[string]string{"OPENAI_AGENTS_DISABLE_TRACING": "1"}),
			recovery: Recovery{Store: temporalService, CallTimeout: temporalCallTimeout}},
		claude,
		noRetry,
		{name: "pydantic", dir: "pydantic", script: script, env: openAI(quiet),
			recovery: Recovery{NotApplicable: map[string]string{
				StorePartition:   "persists nothing, so there is no checkpoint store or server to be cut off from",
				Zombie:           "persists nothing, so there is no run another process could take over",
				ConcurrentResume: "has no thread or session two processes could resume",
			}}},
		{name: "pydantic-temporal", dir: "pydantic-temporal", script: script, topology: Topology{Temporal: true},
			env:      openAI(temporal, quiet),
			recovery: Recovery{Store: temporalService, CallTimeout: pydanticCallTimeout}},
	}
}

func adapterNames() []string {
	var names []string
	for _, a := range adapters() {
		names = append(names, a.name)
	}
	return names
}

// Adapter is the column of one adapter. clientTimeout bounds its tool calls.
func Adapter(d *Docker, name string, clientTimeout time.Duration) (AdapterColumn, bool) {
	all := adapters()
	i := slices.IndexFunc(all, func(a adapter) bool { return a.name == name })
	if i < 0 {
		return AdapterColumn{}, false
	}
	a := all[i]
	column := AdapterColumn{
		Dir: a.dir, Topology: a.topology, script: a.script,
		container: ContainerColumn{
			Docker:     d,
			ColumnName: a.name,
			Env: func(slot Slot, run RunSpec) (map[string]string, error) {
				env := map[string]string{
					"SF_RUN_ID":         run.RunID,
					"SF_PROMPT":         taskPrompt(run.Task.Name),
					"SF_SERVICE_URL":    slot.ServiceURL,
					"SF_CLIENT_TIMEOUT": strconv.FormatFloat(clientTimeout.Seconds(), 'f', -1, 64),
				}
				maps.Copy(env, a.env)
				return env, nil
			},
			// a later fault could follow the client's own timeout
			Window: clientTimeout * 2 / 3,
			Faults: a.recovery,
		},
	}
	if a.transcript {
		column.container.Confirm = confirmTranscript(d)
	}
	return column, true
}

// build builds the adapter's image from the repository at root and returns the
// column that runs it
func (c AdapterColumn) build(ctx context.Context, d *Docker, root string) (AdapterColumn, error) {
	image, err := d.Build(ctx, filepath.Join(root, adaptersDir, c.Dir), "Dockerfile", adapterRepository+c.Dir)
	if err != nil {
		return c, fmt.Errorf("build adapter %s: %w", c.Dir, err)
	}
	c.container.Image = image
	return c, nil
}

// topologyFor is the column's slot for one task
func (c AdapterColumn) topologyFor(task tasks.Task) Topology {
	t := c.Topology
	t.Script = c.script(task)
	return t
}

// transcriptWait waits until the Claude CLI's session file holds a tool_use of
// an adapter that has no result, for at most the seconds it is given. The CLI
// writes it a while after the call has left, and cannot resume without it.
const transcriptWait = `
import json, pathlib, sys, time

deadline = time.monotonic() + float(sys.argv[1])
while True:
    used, answered = set(), set()
    for path in pathlib.Path.home().glob(".claude/projects/*/*.jsonl"):
        for line in path.read_text(errors="replace").splitlines():
            try:
                content = json.loads(line)["message"]["content"]
            except (ValueError, TypeError, KeyError):
                continue
            for block in content if isinstance(content, list) else []:
                if block.get("type") == "tool_use" and block.get("name", "").startswith("mcp__sf__"):
                    used.add(block["id"])
                elif block.get("type") == "tool_result":
                    answered.add(block["tool_use_id"])
    if used - answered:
        sys.exit(0)
    if time.monotonic() > deadline:
        sys.exit("no pending tool_use in the transcript")
    time.sleep(0.02)
`

// far above what the CLI takes to write it; the fault window ends the run long before
const transcriptSeconds = "5"

func confirmTranscript(d *Docker) func(context.Context, string, ledger.Barrier) error {
	return func(ctx context.Context, container string, _ ledger.Barrier) error {
		if _, err := d.Exec(ctx, container, "python", "-c", transcriptWait, transcriptSeconds); err != nil {
			return fmt.Errorf("transcript: %w", err)
		}
		return nil
	}
}
