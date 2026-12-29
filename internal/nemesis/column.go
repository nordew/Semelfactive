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
	// Faults is what F8 to F10 can do to the column.
	Faults Recovery
}

// Recovery returns Faults.
func (c ContainerColumn) Recovery() Recovery { return c.Faults }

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
	spec := ContainerSpec{
		Project: slot.Project, Image: cmp.Or(c.Image, slot.ToolsImage), Env: env, Command: c.Command, Control: c.Control,
	}
	if c.Faults.DiskState {
		spec.Volume = stateDir
	}
	id, err := c.Docker.Create(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", c.ColumnName, err)
	}
	r := &containerRuntime{column: c, id: id, spec: spec}
	if err := c.Docker.Start(ctx, id); err != nil {
		return nil, errors.Join(fmt.Errorf("start %s: %w", c.ColumnName, err), r.Close(context.WithoutCancel(ctx)))
	}
	return r, nil
}

// where an adapter and the give-up canary keep what they resume from
const stateDir = "/state"

type containerRuntime struct {
	column ContainerColumn
	id     string
	spec   ContainerSpec
}

// Stop pauses the process, the zombie of F9.
func (r *containerRuntime) Stop(ctx context.Context) error {
	if err := r.column.Docker.Pause(ctx, r.id); err != nil {
		return fmt.Errorf("stop runtime: %w", err)
	}
	return nil
}

// Continue lets a stopped process run on.
func (r *containerRuntime) Continue(ctx context.Context) error {
	if err := r.column.Docker.Continue(ctx, r.id); err != nil {
		return fmt.Errorf("continue runtime: %w", err)
	}
	return nil
}

// Exit blocks until the container has exited.
func (r *containerRuntime) Exit(ctx context.Context) (int, error) {
	code, err := r.column.Docker.Wait(ctx, r.id)
	if err != nil {
		return 0, fmt.Errorf("wait for runtime: %w", err)
	}
	return code, nil
}

// Second creates a second container of the column, on this one's state when the
// state is on disk.
func (r *containerRuntime) Second(ctx context.Context) (Runtime, error) {
	spec := r.spec
	if spec.Volume != "" {
		spec.Volume, spec.VolumesFrom = "", r.id
	}
	id, err := r.column.Docker.Create(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("second runtime: %w", err)
	}
	return &containerRuntime{column: r.column, id: id, spec: spec}, nil
}

// ResumeWith starts both containers at once.
func (r *containerRuntime) ResumeWith(ctx context.Context, second Runtime) error {
	other, ok := second.(*containerRuntime)
	if !ok {
		return errNotRecoverable
	}
	if err := r.column.Docker.StartTogether(ctx, r.id, other.id); err != nil {
		return fmt.Errorf("resume twice: %w", err)
	}
	return nil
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
		return "", fmt.Errorf("%w: runtime exited with %d", errNoClaim, code)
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
			return "", fmt.Errorf("%w: unknown claim %q", errNoClaim, tail(report))
		}
		return report, nil
	}
	return "", errNoClaim
}

func (r *containerRuntime) Close(ctx context.Context) error {
	if err := r.column.Docker.Remove(ctx, r.id); err != nil {
		return fmt.Errorf("remove runtime: %w", err)
	}
	return nil
}

const canaryNA = "the canaries have no store, no takeover and no session"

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
		Faults: Recovery{NotApplicable: map[string]string{
			StorePartition:   canaryNA,
			Zombie:           canaryNA,
			ConcurrentResume: canaryNA,
		}},
	}
}
