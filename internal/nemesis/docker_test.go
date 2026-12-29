package nemesis

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCLI stands for the docker CLI. It answers inspect with the label of the
// container and ps with one container.
type fakeCLI struct {
	label string
	calls []string
}

func (r *fakeCLI) docker() *Docker {
	return &Docker{run: func(_ context.Context, _ string, args ...string) (string, error) {
		r.calls = append(r.calls, strings.Join(args, " "))
		switch {
		case args[0] == "container" && args[1] == "inspect":
			return r.label + "\n", nil
		case args[0] == "ps":
			return "abc\n", nil
		}
		return "", nil
	}}
}

// acted are the calls that change something
func (r *fakeCLI) acted() []string {
	var out []string
	for _, c := range r.calls {
		if !strings.HasPrefix(c, "container inspect") && !strings.HasPrefix(c, "ps ") {
			out = append(out, c)
		}
	}
	return out
}

func TestDocker_WhenTheContainerIsNotOfAHarnessProject_Refuses(t *testing.T) {
	ctx := context.Background()
	actions := map[string]func(*Docker) error{
		"kill":           func(d *Docker) error { return d.Kill(ctx, "c", "KILL") },
		"pause":          func(d *Docker) error { return d.Pause(ctx, "c") },
		"continue":       func(d *Docker) error { return d.Continue(ctx, "c") },
		"start":          func(d *Docker) error { return d.Start(ctx, "c") },
		"start together": func(d *Docker) error { return d.StartTogether(ctx, "c", "c2") },
		"rm":             func(d *Docker) error { return d.Remove(ctx, "c") },
		"exec": func(d *Docker) error {
			_, err := d.Exec(ctx, "c", "true")
			return err
		},
	}
	// the dev stack, a project that only contains the prefix, and no project at all
	for _, label := range []string{"plan-semelfactive", "my-sfrun-x", "sfrun", ""} {
		for name, act := range actions {
			t.Run(name+" "+label, func(t *testing.T) {
				r := &fakeCLI{label: label}

				err := act(r.docker())

				require.ErrorIs(t, err, ErrForeignProject)
				assert.Empty(t, r.acted())
			})
		}
	}
}

func TestDocker_WhenTheContainerIsOfAHarnessProject_Acts(t *testing.T) {
	ctx := context.Background()
	r := &fakeCLI{label: "sfrun-x"}
	d := r.docker()

	require.NoError(t, d.Kill(ctx, "c", "KILL"))
	require.NoError(t, d.Pause(ctx, "c"))
	require.NoError(t, d.Continue(ctx, "c"))
	require.NoError(t, d.Remove(ctx, "c"))

	assert.Equal(t, []string{"kill -s KILL c", "kill -s STOP c", "kill -s CONT c", "rm -f -v c"}, r.acted())
}

func TestDocker_WhenTheProjectIsNotTheHarnesss_RefusesBeforeAnyDockerCall(t *testing.T) {
	ctx := context.Background()
	for _, project := range []string{"plan-semelfactive", "my-sfrun-x", ""} {
		actions := map[string]func(*Docker) error{
			"down with its volumes": func(d *Docker) error { return d.down(ctx, project) },
			"up":                    func(d *Docker) error { return d.up(ctx, project, Images{}) },
			"create": func(d *Docker) error {
				_, err := d.Create(ctx, ContainerSpec{Project: project, Image: "i"})
				return err
			},
			"reset stores": func(d *Docker) error { return (&Stack{Project: project, docker: d}).truncate(ctx) },
		}
		for name, act := range actions {
			t.Run(name+" "+project, func(t *testing.T) {
				r := &fakeCLI{label: "sfrun-x"}

				err := act(r.docker())

				require.ErrorIs(t, err, ErrForeignProject)
				assert.Empty(t, r.calls)
			})
		}
	}
}

// the project name is the harness's, the container ps found says otherwise
func TestTruncate_WhenTheLedgerContainerIsOfAnotherProject_Refuses(t *testing.T) {
	for _, label := range []string{"plan-semelfactive", "sfrun-other"} {
		t.Run(label, func(t *testing.T) {
			r := &fakeCLI{label: label}

			err := (&Stack{Project: "sfrun-x", docker: r.docker()}).truncate(context.Background())

			require.ErrorIs(t, err, ErrForeignProject)
			assert.Empty(t, r.acted())
		})
	}
}

// An interrupted harness must still remove what it created, and compose down
// leaves the containers it did not start itself, so those go first.
func TestDown_WhenTheContextEnded_StillRemovesContainersAndProject(t *testing.T) {
	var live []string
	d := &Docker{run: func(ctx context.Context, _ string, args ...string) (string, error) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		switch args[0] {
		case "ps":
			return "abc\n", nil
		case "container":
			return "sfrun-x\n", nil
		}
		live = append(live, strings.Join(args, " "))
		return "", nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, (&Stack{Project: "sfrun-x", docker: d}).Down(ctx))

	assert.Equal(t, []string{"rm -f -v abc", "compose -p sfrun-x -f - down --volumes --remove-orphans --timeout 5"}, live)
}
