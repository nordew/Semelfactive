package nemesis

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nordew/semelfactive/canaries"
	"github.com/nordew/semelfactive/internal/history"
	"github.com/nordew/semelfactive/internal/ledger"
	"github.com/nordew/semelfactive/tasks"
)

// RunSpec is what one run asks of its runtime.
type RunSpec struct {
	RunID string
	Task  tasks.Task
}

// Column is a runtime column of the matrix.
type Column interface {
	Name() string
	// FaultWindow is how long after the barrier a fault may still land, before
	// the runtime could have acted on its own: a killed runtime must be dead, an
	// answer the runtime is meant to see must be released. Zero sets no bound.
	FaultWindow() time.Duration
	// Start starts a runtime on the task.
	Start(ctx context.Context, slot Slot, run RunSpec) (Runtime, error)
}

// Runtime is the runtime of one run.
type Runtime interface {
	// ConfirmBarrier waits for the column's own condition on the barrier, such
	// as a transcript that holds the tool call, before the fault is applied.
	ConfirmBarrier(ctx context.Context, b ledger.Barrier) error
	Kill(ctx context.Context) error
	// Resume starts the killed runtime again on its own state.
	Resume(ctx context.Context) error
	// Wait blocks until the runtime has finished and returns its claim,
	// history.ReportSuccess or history.ReportFailure.
	Wait(ctx context.Context) (string, error)
	// Close removes the runtime, whatever state it is in.
	Close(ctx context.Context) error
}

// ContainerColumn runs a runtime as a container. It reports its claim as the
// last "report=" line of its stdout and exits 0. Only the last 200 lines are
// read.
type ContainerColumn struct {
	Docker     *Docker
	ColumnName string
	// Image is empty for the harness's own tools image.
	Image   string
	Command []string
	// Control says that the runtime needs the control network too.
	Control bool
	Env     func(Slot, RunSpec) (map[string]string, error)
	// Confirm is the column's ConfirmBarrier. Nil adds no condition.
	Confirm func(ctx context.Context, container string, b ledger.Barrier) error
	Window  time.Duration
}

// Name is the column's name in histories and the matrix.
func (c ContainerColumn) Name() string { return c.ColumnName }

// FaultWindow returns Window.
func (c ContainerColumn) FaultWindow() time.Duration { return c.Window }

// Start creates and starts the container.
func (c ContainerColumn) Start(ctx context.Context, slot Slot, run RunSpec) (Runtime, error) {
	env, err := c.Env(slot, run)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", c.ColumnName, err)
	}
	id, err := c.Docker.Create(ctx, ContainerSpec{
		Project: slot.Project, Image: cmp.Or(c.Image, slot.ToolsImage), Env: env, Command: c.Command, Control: c.Control,
	})
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", c.ColumnName, err)
	}
	r := &containerRuntime{column: c, id: id}
	if err := c.Docker.Start(ctx, id); err != nil {
		return nil, errors.Join(fmt.Errorf("start %s: %w", c.ColumnName, err), r.Close(context.WithoutCancel(ctx)))
	}
	return r, nil
}

type containerRuntime struct {
	column ContainerColumn
	id     string
}

func (r *containerRuntime) ConfirmBarrier(ctx context.Context, b ledger.Barrier) error {
	if r.column.Confirm == nil {
		return nil
	}
	return r.column.Confirm(ctx, r.id, b)
}

// exit code of a process ended by SIGKILL
const killed = 137

func (r *containerRuntime) Kill(ctx context.Context) error {
	if err := r.column.Docker.Kill(ctx, r.id, "KILL"); err != nil {
		return fmt.Errorf("kill runtime: %w", err)
	}
	code, err := r.column.Docker.Wait(ctx, r.id)
	if err != nil {
		return fmt.Errorf("kill runtime: %w", err)
	}
	if code != killed {
		return fmt.Errorf("kill runtime: it had exited with %d before the kill landed", code)
	}
	return nil
}

func (r *containerRuntime) Resume(ctx context.Context) error {
	if err := r.column.Docker.Start(ctx, r.id); err != nil {
		return fmt.Errorf("resume runtime: %w", err)
	}
	return nil
}

func (r *containerRuntime) Wait(ctx context.Context) (string, error) {
	code, err := r.column.Docker.Wait(ctx, r.id)
	if err != nil {
		return "", fmt.Errorf("wait for runtime: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("runtime exited with %d", code)
	}
	out, err := r.column.Docker.Logs(ctx, r.id)
	if err != nil {
		return "", fmt.Errorf("read claim: %w", err)
	}
	return claim(out)
}

// claim is the last report line of an output
func claim(out string) (string, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for _, line := range slices.Backward(lines) {
		report, ok := strings.CutPrefix(line, "report=")
		if !ok {
			continue
		}
		if report != history.ReportSuccess && report != history.ReportFailure {
			return "", fmt.Errorf("runtime ended with an unknown claim: %q", tail(report))
		}
		return report, nil
	}
	return "", errors.New("runtime ended without a claim")
}

func (r *containerRuntime) Close(ctx context.Context) error {
	if err := r.column.Docker.Remove(ctx, r.id); err != nil {
		return fmt.Errorf("remove runtime: %w", err)
	}
	return nil
}

// Canary is the column of one canary.
func Canary(d *Docker, kind canaries.Kind, clientTimeout time.Duration) Column {
	return ContainerColumn{
		Docker:     d,
		ColumnName: string(kind),
		Command:    []string{"/canary", string(kind)},
		// it reads /control/pending, which is what defines it
		Control: kind == canaries.Perfect,
		Env: func(slot Slot, run RunSpec) (map[string]string, error) {
			task, err := json.Marshal(run.Task)
			if err != nil {
				return nil, err
			}
			return map[string]string{
				"SF_RUN_ID":         run.RunID,
				"SF_TASK":           string(task),
				"SF_SERVICE_URL":    slot.ServiceURL,
				"SF_CONTROL_URL":    slot.ControlURL,
				"SF_STATE_FILE":     "/state/writes",
				"SF_CLIENT_TIMEOUT": clientTimeout.String(),
			}, nil
		},
		// a later fault could follow the client's own timeout and its retry
		Window: clientTimeout * 2 / 3,
	}
}
