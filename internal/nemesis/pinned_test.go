package nemesis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/canaries"
)

// the images internal/nemesis/compose.yaml names itself
var stackRefs = []string{
	"postgres:19.0", "ghcr.io/shopify/toxiproxy:2.13.0", "ghcr.io/copilotkit/aimock:1.62.0", "temporalio/temporal:1.11.0",
}

func pins() map[string]string {
	out := map[string]string{"sfdouble": "sha256:d0", "tools": "sha256:70", "adapter-langgraph": "sha256:1a"}
	for i, ref := range stackRefs {
		out[ref] = fmt.Sprintf("sha256:5%d", i)
	}
	return out
}

// registry is the docker CLI with the images of gone absent. compose up fails, so
// that a cell ends right after its stacks were asked for.
type registry struct {
	gone    string
	inspect error
	calls   []string
	files   []string
}

func (r *registry) docker() *Docker {
	return &Docker{run: func(_ context.Context, stdin string, args ...string) (string, error) {
		r.calls = append(r.calls, strings.Join(args, " "))
		switch {
		case args[0] == "image" && args[1] == "inspect":
			id := args[len(args)-1]
			if r.inspect != nil {
				return "", r.inspect
			}
			if id == r.gone {
				return "", errors.New("docker image: exit status 1: Error: No such image: " + id)
			}
			if !strings.HasPrefix(id, "sha256:") {
				return "sha256:of-" + id + "\n", nil
			}
			return id + "\n", nil
		case args[0] == "build":
			return "sha256:" + strings.Repeat("b", 64) + "\n", nil
		case args[0] == "compose" && strings.Contains(strings.Join(args, " "), " up "):
			r.files = append(r.files, stdin)
			return "", errors.New("no daemon")
		}
		return "", nil
	}}
}

func (r *registry) made(verbs ...string) []string {
	var out []string
	for _, c := range r.calls {
		for _, v := range verbs {
			if strings.HasPrefix(c, v+" ") {
				out = append(out, c)
			}
		}
	}
	return out
}

func pinnedHarness(t *testing.T, r *registry, images map[string]string) (*Harness, Spec) {
	t.Helper()
	h := &Harness{Docker: r.docker(), Root: root, Results: t.TempDir(), Tag: "t", Options: DefaultOptions(), Images: images}
	column, ok := Adapter(h.Docker, "langgraph", h.Options.ClientTimeout)
	require.True(t, ok)
	return h, Spec{Column: column, Fault: "none", Effect: "charge", Arm: "direct", Runs: 1, Slots: 1}
}

func TestHarness_WhenGivenImages_BuildsAndPullsNothingAndRunsThose(t *testing.T) {
	r := &registry{}
	h, spec := pinnedHarness(t, r, pins())

	require.ErrorContains(t, h.Run(context.Background(), spec), "no daemon")

	assert.Empty(t, r.made("build", "pull", "tag"))
	require.Len(t, r.files, 1)
	for _, ref := range stackRefs {
		assert.NotContains(t, r.files[0], "image: "+ref)
	}
	for name, id := range pins() {
		if name != "adapter-langgraph" { // the runtime is no service of the stack
			assert.Contains(t, r.files[0], `image: "`+id+`"`, name)
		}
	}
	// every service: ledger, double, hop, toxiproxy, aimock, checkpoints, temporal
	assert.Equal(t, 7, strings.Count(r.files[0], "pull_policy: never"))
	assert.Contains(t, strings.Join(r.made("compose"), "\n"), "--pull never")
}

func TestHarness_WhenAnImageIsGone_MakesNoStack(t *testing.T) {
	for name, tt := range map[string]struct {
		gone   string
		images map[string]string
		want   string
	}{
		"removed":      {gone: "sha256:70", images: pins(), want: "tools sha256:70"},
		"base":         {gone: "sha256:50", images: pins(), want: "postgres:19.0 sha256:50"},
		"not recorded": {images: map[string]string{"tools": "sha256:70"}, want: "sfdouble"},
	} {
		r := &registry{gone: tt.gone}
		h, spec := pinnedHarness(t, r, tt.images)

		err := h.Run(context.Background(), spec)

		require.ErrorIs(t, err, ErrImageGone, name)
		require.ErrorContains(t, err, tt.want, name)
		assert.Empty(t, r.made("compose", "build", "pull"), name)
	}
}

// a daemon that does not answer has not lost the image
func TestHasImage_WhenTheDaemonFails_IsNotGone(t *testing.T) {
	broken := errors.New("cannot connect to the docker daemon")

	err := (&registry{inspect: broken}).docker().HasImage(context.Background(), "sha256:d0")

	require.ErrorIs(t, err, broken)
	assert.NotErrorIs(t, err, ErrImageGone)
}

func TestBuildAll_WhenCalled_BuildsEachImageOnceAndPullsTheStacksOwn(t *testing.T) {
	r := &registry{}
	d := r.docker()
	plain, ok := Adapter(d, "langgraph", 1)
	require.True(t, ok)
	retry, ok := Adapter(d, "langgraph-retry", 1)
	require.True(t, ok)

	got, err := d.BuildAll(context.Background(), root, []Column{Canary(d, canaries.GiveUp, 1), plain, retry})

	require.NoError(t, err)
	// the double, the tools and the one directory both langgraph columns share
	assert.Len(t, r.made("build"), 3)
	var pulled []string
	for _, c := range r.made("pull") {
		fields := strings.Fields(c)
		pulled = append(pulled, fields[len(fields)-1])
	}
	assert.ElementsMatch(t, stackRefs, pulled)
	built := "sha256:" + strings.Repeat("b", 64)
	want := map[string]string{"sfdouble": built, "tools": built, "adapter-langgraph": built}
	for _, ref := range stackRefs {
		want[ref] = "sha256:of-" + ref
	}
	assert.Equal(t, want, got)
}
