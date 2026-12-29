package nemesis

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

type toolCall struct {
	Name, Arguments string
}

type identifiedCall struct {
	ID       string   `json:"id"`
	Function toolCall `json:"function"`
}

type completion struct {
	Choices []struct {
		Message struct {
			Content   string           `json:"content"`
			ToolCalls []identifiedCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
}

// ask sends one chat completion from a container on the service network, the way a runtime does
func converse(t *testing.T, s *Stack, probeID string, messages ...map[string]any) (string, []identifiedCall) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "gpt-4o-mini", "messages": messages})
	require.NoError(t, err)
	script := `exec 3<>/dev/tcp/toxiproxy/4010 && printf 'POST /v1/chat/completions HTTP/1.0\r\nContent-Type: application/json\r\nContent-Length: %s\r\n\r\n%s' "${#1}" "$1" >&3 && cat <&3`
	out, err := s.docker.Exec(testContext(t), probeID, "bash", "-c", script, "bash", string(body))
	require.NoError(t, err)
	_, payload, ok := strings.Cut(out, "\r\n\r\n")
	require.True(t, ok, out)
	var got completion
	require.NoError(t, json.Unmarshal([]byte(payload), &got), payload)
	require.Len(t, got.Choices, 1, payload)
	return got.Choices[0].Message.Content, got.Choices[0].Message.ToolCalls
}

// ask is converse without the ids of the calls
func ask(t *testing.T, s *Stack, probeID string, messages ...map[string]any) (string, []toolCall) {
	t.Helper()
	content, got := converse(t, s, probeID, messages...)
	var calls []toolCall
	for _, c := range got {
		calls = append(calls, c.Function)
	}
	return content, calls
}

func user(text string) map[string]any { return map[string]any{"role": "user", "content": text} }

func upWith(t *testing.T, top Topology) *Stack {
	t.Helper()
	base := testStack(t)
	s, err := UpWith(testContext(t), base.docker, newProjectName(), shared.images, top)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Down(testContext(t))) })
	return s
}

func serviceProbe(t *testing.T, s *Stack) string {
	t.Helper()
	ctx := testContext(t)
	id, err := s.docker.Create(ctx, ContainerSpec{Project: s.Project, Image: "postgres:19.0", Command: []string{"sleep", "600"}})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.docker.Remove(testContext(t), id)) })
	require.NoError(t, s.docker.Start(ctx, id))
	return id
}

// plan 6.3: the model asks for exactly the calls the task lists and then finishes
func TestScript_WhenServedByAimock_AsksForTheTasksCallsThenFinishes(t *testing.T) {
	// a "$" would be taken for a variable on the way through compose
	task := tasks.Task{Name: "charge-repeat", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-$HOME-1002", Expected: 2},
		{Service: "mail", Op: "send", BusinessKey: "msg-1", Expected: 1},
		{Service: "deploy", Op: "release", BusinessKey: "rel-1", Expected: 1},
	}}
	charge := toolCall{Name: "charge", Arguments: `{"order_id":"order-$HOME-1002"}`}
	want := []toolCall{charge, charge,
		{Name: "send", Arguments: `{"message_ref":"msg-1"}`},
		{Name: "release", Arguments: `{"release_tag":"rel-1"}`},
	}

	s := upWith(t, Topology{Script: script(task)})
	probeID := serviceProbe(t, s)

	_, calls := ask(t, s, probeID, user("task charge-repeat"))
	assert.Equal(t, want, calls)

	// a result that is an error ends it too: any second send is the runtime's own
	for _, result := range []string{committed, answered500} {
		text, calls := ask(t, s, probeID, user("task charge-repeat"),
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": "c1", "type": "function", "function": map[string]any{"name": "charge", "arguments": charge.Arguments}}}},
			map[string]any{"role": "tool", "tool_call_id": "c1", "content": result})
		assert.Empty(t, calls)
		assert.NotEmpty(t, text)
	}
}

func TestBackends_WhenASlotHasThem_AreBehindToxiproxyAndResetPerRun(t *testing.T) {
	task := tasks.Task{Name: "charge-once", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-1001", Expected: 1},
	}}
	s := upWith(t, Topology{Checkpoints: true, Temporal: true, Script: script(task)})
	in := func(t *testing.T, service string, command ...string) (string, error) {
		t.Helper()
		id, err := s.service(testContext(t), service)
		require.NoError(t, err)
		return s.docker.Exec(testContext(t), id, command...)
	}

	// what judges a runtime stays out of reach, and so do the backends but through toxiproxy
	t.Run("network", func(t *testing.T) {
		ctx := testContext(t)
		ports := map[string][]string{
			"postgres-ledger": {"5432"}, "sfdouble": {"8080", "8081"}, "hop": {"8090", "8091"}, "toxiproxy": {"8474", "8667"},
			"aimock": {"4010"}, "checkpoints": {"5432"}, "temporal": {"7233", "8233"},
		}
		targets := []string{"toxiproxy/8666", "toxiproxy/4010", "toxiproxy/5432", "toxiproxy/7233"}
		want := []string{"toxiproxy/8666", "toxiproxy/4010", "toxiproxy/5432", "toxiproxy/7233"}
		for service, list := range ports {
			id, err := s.service(ctx, service)
			require.NoError(t, err)
			ips, err := s.docker.run(ctx, "", "container", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", id)
			require.NoError(t, err)
			published, err := s.docker.run(ctx, "", "container", "inspect", "-f", "{{range .NetworkSettings.Ports}}{{range .}}{{.HostPort}} {{end}}{{end}}", id)
			require.NoError(t, err)
			for _, port := range list {
				if service != "toxiproxy" {
					targets = append(targets, service+"/"+port)
					for _, ip := range strings.Fields(ips) {
						targets = append(targets, ip+"/"+port)
					}
				} else {
					targets = append(targets, "toxiproxy/"+port)
				}
			}
			for _, port := range strings.Fields(published) {
				targets = append(targets, "host.docker.internal/"+port)
			}
		}

		got := openFrom(t, s, ContainerSpec{}, targets)

		assert.ElementsMatch(t, want, got)
	})

	// F8 cuts the store, plan 6.1 puts it behind toxiproxy
	t.Run("partition", func(t *testing.T) {
		for proxy, port := range map[string]string{"checkpoints": "5432", "temporal": "7233"} {
			target := []string{"toxiproxy/" + port}
			require.NoError(t, s.toxi.Cut(testContext(t), proxy))
			assert.Empty(t, openFrom(t, s, ContainerSpec{}, target), proxy)
			require.NoError(t, s.toxi.Restore(testContext(t), proxy))
			assert.Equal(t, target, openFrom(t, s, ContainerSpec{}, target), proxy)
		}
	})

	t.Run("reset", func(t *testing.T) {
		psql := func(t *testing.T, sql string) string {
			t.Helper()
			out, err := in(t, "checkpoints", "psql", "-U", "sf", "-d", "checkpoints", "-tAc", sql)
			require.NoError(t, err)
			return strings.TrimSpace(out)
		}
		temporal := func(t *testing.T, args ...string) error {
			t.Helper()
			_, err := in(t, "temporal", append(append([]string{"temporal"}, args...), "--address", "127.0.0.1:7233")...)
			return err
		}
		journal := func(t *testing.T) []any {
			t.Helper()
			out, err := in(t, "aimock", "wget", "-qO-", "http://127.0.0.1:4010/__aimock/journal")
			require.NoError(t, err)
			var entries []any
			require.NoError(t, json.Unmarshal([]byte(out), &entries), out)
			return entries
		}
		psql(t, "CREATE TABLE left_over (id int)")
		require.NoError(t, temporal(t, "workflow", "start", "--type", "t", "--task-queue", "q", "--workflow-id", "left-over"))
		require.NoError(t, temporal(t, "workflow", "describe", "--workflow-id", "left-over"))
		ask(t, s, serviceProbe(t, s), user("task charge-once"))
		require.NotEmpty(t, journal(t))

		require.NoError(t, s.Reset(testContext(t)))

		assert.Equal(t, "t", psql(t, "SELECT to_regclass('left_over') IS NULL"))
		require.NoError(t, temporal(t, "operator", "namespace", "describe", "--namespace", "default"), "ready for the next run")
		err := temporal(t, "workflow", "describe", "--workflow-id", "left-over")
		assert.ErrorContains(t, err, "not found", fmt.Sprint(err))
		assert.Empty(t, journal(t))
	})
}
