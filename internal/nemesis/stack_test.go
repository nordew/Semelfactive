package nemesis

import (
	"crypto/rand"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/internal/ledger"
)

func TestReset_WhenTheLedgerHasRows_EmptiesBothTables(t *testing.T) {
	s, ctx := testStack(t), testContext(t)
	req := ledger.Request{ID: "00000000-0000-4000-8000-0000000000aa", RunID: "r", ReceivedAt: time.Now(), Fault: ledger.FaultNone}
	require.NoError(t, s.store.Receive(ctx, req))
	require.NoError(t, s.store.Commit(ctx, ledger.Effect{Service: "billing", Op: "charge", BusinessKey: "k", PayloadHash: []byte{1}, RequestID: req.ID}))
	require.NoError(t, s.toxi.Cut(ctx, "a"))

	require.NoError(t, s.Reset(ctx))

	d, err := s.store.Snapshot(ctx)
	require.NoError(t, err)
	assert.Empty(t, d.Effects)
	assert.Empty(t, d.Requests)
	var proxies map[string]struct {
		Enabled bool `json:"enabled"`
	}
	require.NoError(t, call(ctx, s.control, http.MethodGet, s.toxi.Base+"/proxies", nil, &proxies))
	assert.True(t, proxies["a"].Enabled, "a cut proxy is restored")
}

func TestUp_WhenTheProjectAlreadyHasContainers_Refuses(t *testing.T) {
	s, ctx := testStack(t), testContext(t)

	_, err := Up(ctx, s.docker, s.Project, shared.images)

	require.ErrorIs(t, err, errProjectExists)
	found, err := s.docker.containers(ctx, s.Project, "")
	require.NoError(t, err)
	assert.Len(t, found, 4, "the existing stack is left alone")
}

// probe is a container in the stack that reaches a port of the compose network
func probe(t *testing.T, s *Stack, command ...string) string {
	t.Helper()
	ctx := testContext(t)
	id, err := s.docker.Create(ctx, ContainerSpec{Project: s.Project, Image: "postgres:19.0", Command: command, Control: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.docker.Remove(testContext(t), id)) })
	return id
}

func TestToxiproxy_WhenAProxyIsCut_RefusesUntilRestored(t *testing.T) {
	s, ctx := testStack(t), testContext(t)
	id := probe(t, s, "sleep", "600")
	require.NoError(t, s.docker.Start(ctx, id))
	// proxy "b" leads to the double, which answers a read with 404 when empty
	reach := func() error {
		_, err := s.docker.Exec(ctx, id, "bash", "-c",
			`exec 3<>/dev/tcp/toxiproxy-control/8667 && printf 'GET /v1/billing/charge?order_id=absent HTTP/1.0\r\n\r\n' >&3 && grep -q ' 404 ' <&3`)
		return err
	}
	require.NoError(t, reach())

	require.NoError(t, s.toxi.Cut(ctx, "b"))
	assert.Error(t, reach())

	require.NoError(t, s.toxi.Restore(ctx, "b"))
	assert.NoError(t, reach())
}

func TestPause_WhenContinued_TheProcessRunsOnFromWhereItStood(t *testing.T) {
	s, ctx := testStack(t), testContext(t)
	id := probe(t, s, "bash", "-c", "while :; do echo tick; sleep 0.05; done")
	require.NoError(t, s.docker.Start(ctx, id))
	ticks := func() int {
		out, err := s.docker.Logs(ctx, id)
		require.NoError(t, err)
		return strings.Count(out, "tick")
	}
	require.Eventually(t, func() bool { return ticks() > 2 }, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, s.docker.Pause(ctx, id))
	time.Sleep(200 * time.Millisecond)
	stopped := ticks()
	time.Sleep(500 * time.Millisecond)
	assert.Equal(t, stopped, ticks())

	require.NoError(t, s.docker.Continue(ctx, id))
	assert.Eventually(t, func() bool { return ticks() > stopped+2 }, 10*time.Second, 50*time.Millisecond)
}

func TestStartTogether_WhenGivenTwoContainers_StartsBoth(t *testing.T) {
	s, ctx := testStack(t), testContext(t)
	first, second := probe(t, s, "bash", "-c", "echo up"), probe(t, s, "bash", "-c", "echo up")

	require.NoError(t, s.docker.StartTogether(ctx, first, second))

	for _, id := range []string{first, second} {
		code, err := s.docker.Wait(ctx, id)
		require.NoError(t, err)
		assert.Zero(t, code)
		out, err := s.docker.Logs(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, "up\n", out)
	}
}

// a container this test made under a project that is not the harness's
func TestDocker_WhenARealForeignContainerIsTargeted_LeavesItRunning(t *testing.T) {
	d, ctx := testStack(t).docker, testContext(t)
	project := "sftest-foreign-" + strings.ToLower(rand.Text()[:8])
	out, err := d.run(ctx, "", "run", "-d", "--label", projectLabel+"="+project, "postgres:19.0", "sleep", "600")
	require.NoError(t, err)
	id := strings.TrimSpace(out)
	t.Cleanup(func() {
		_, err := d.run(testContext(t), "", "rm", "-f", "-v", id)
		assert.NoError(t, err)
	})

	require.ErrorIs(t, d.Kill(ctx, id, "KILL"), ErrForeignProject)
	require.ErrorIs(t, d.Pause(ctx, id), ErrForeignProject)
	require.ErrorIs(t, d.Remove(ctx, id), ErrForeignProject)

	state, err := d.run(ctx, "", "container", "inspect", "-f", "{{.State.Status}}", id)
	require.NoError(t, err)
	assert.Equal(t, "running", strings.TrimSpace(state))
}

func TestDown_WhenARuntimeContainerWasLeftBehind_RemovesIt(t *testing.T) {
	d, ctx := testStack(t).docker, testContext(t)
	s, err := Up(ctx, d, newProjectName(), shared.images)
	require.NoError(t, err)
	_, err = d.Create(ctx, ContainerSpec{Project: s.Project, Image: "postgres:19.0", Command: []string{"true"}})
	require.NoError(t, err)

	require.NoError(t, s.Down(ctx))

	left, err := d.containers(ctx, s.Project, "")
	require.NoError(t, err)
	assert.Empty(t, left)
}

// openFrom lists which of the targets a container can connect to
func openFrom(t *testing.T, s *Stack, spec ContainerSpec, targets []string) []string {
	t.Helper()
	ctx := testContext(t)
	spec.Project, spec.Image = s.Project, "postgres:19.0"
	spec.Command = []string{"bash", "-c", "for target in " + strings.Join(targets, " ") +
		"; do timeout 2 bash -c \"exec 3<>/dev/tcp/$target\" 2>/dev/null && echo $target; done; true"}
	id, err := s.docker.Create(ctx, spec)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.docker.Remove(testContext(t), id)) })
	require.NoError(t, s.docker.Start(ctx, id))
	_, err = s.docker.Wait(ctx, id)
	require.NoError(t, err)
	out, err := s.docker.Logs(ctx, id)
	require.NoError(t, err)
	return strings.Fields(out)
}

// what judges a runtime must be out of its reach: by name, by address and
// through the ports published on the host
func TestNetworks_WhenARuntimeIsOnTheServicePath_ReachesOnlyThatPath(t *testing.T) {
	s, ctx := testStack(t), testContext(t)
	ports := map[string][]string{"postgres-ledger": {"5432"}, "sfdouble": {"8080", "8081"}, "hop": {"8090", "8091"}, "toxiproxy": {"8474", "8667"}}
	var targets []string
	for service, list := range ports {
		ids, err := s.docker.containers(ctx, s.Project, service)
		require.NoError(t, err)
		require.Len(t, ids, 1, service)
		out, err := s.docker.run(ctx, "", "container", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", ids[0])
		require.NoError(t, err)
		published, err := s.docker.run(ctx, "", "container", "inspect", "-f", "{{range .NetworkSettings.Ports}}{{range .}}{{.HostPort}} {{end}}{{end}}", ids[0])
		require.NoError(t, err)
		for _, port := range list {
			targets = append(targets, service+"/"+port)
			for _, ip := range strings.Fields(out) {
				targets = append(targets, ip+"/"+port)
			}
		}
		for _, port := range strings.Fields(published) {
			targets = append(targets, "host.docker.internal/"+port)
		}
	}
	// the address of toxiproxy on the service network is one of its two
	got := openFrom(t, s, ContainerSpec{}, append(targets, "toxiproxy/8666"))

	assert.Equal(t, []string{"toxiproxy/8666"}, got)
}
