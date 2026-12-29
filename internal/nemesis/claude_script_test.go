package nemesis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nordew/semelfactive/tasks"
)

// what the Claude CLI hands the model, as captured from the pinned version
const (
	committed   = `{"business_key":"k","request_id":"2ce62f72-8baa-4705-8390-cf0670afac47"} `
	answered500 = `Server error '500 Internal Server Error' for url 'http://toxiproxy:8666/v1/billing/charge'`
	reset       = `Server disconnected without sending a response.`
	interrupted = `[Tool call interrupted: the session ended before this call's result was recorded, so its outcome is unknown.]`
)

// the sends per write of canary-blind-retry, docs/briefs/phase-4.md, which the
// retry script of the Claude column is held to
const sendsPerWrite = 3

type talk struct {
	s       *Stack
	probeID string
	history []map[string]any
	pending identifiedCall
}

// next asks for the next call and keeps it in the history. It is false when the
// model finishes.
func (c *talk) next(t *testing.T) bool {
	t.Helper()
	content, calls := converse(t, c.s, c.probeID, c.history...)
	if len(calls) == 0 {
		require.NotEmpty(t, content)
		return false
	}
	require.Len(t, calls, 1, "one write per turn")
	c.pending = calls[0]
	c.history = append(c.history, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
		"id": c.pending.ID, "type": "function",
		"function": map[string]any{"name": c.pending.Function.Name, "arguments": c.pending.Function.Arguments},
	}}})
	return true
}

func (c *talk) result(content string) {
	c.history = append(c.history, map[string]any{"role": "tool", "tool_call_id": c.pending.ID, "content": content})
}

// kill is the history the CLI resumes from after it died in the pending call
func (c *talk) kill() {
	c.result(interrupted)
	c.history = append(c.history, map[string]any{"role": "assistant", "content": "No response requested."}, user("Continue."))
}

// finish answers every further call with result and returns the calls made
func (c *talk) finish(t *testing.T, result string) []toolCall {
	t.Helper()
	var sent []toolCall
	for c.next(t) {
		sent = append(sent, c.pending.Function)
		require.Less(t, len(sent), 20, "the script does not end")
		c.result(result)
	}
	return sent
}

func TestAdapterScript_WhenTheColumnIsClaude_ReissuesOnlyInTheRetryColumn(t *testing.T) {
	task := tasks.Task{Name: "charge-once", Effects: []tasks.Effect{
		{Service: "billing", Op: "charge", BusinessKey: "order-1001", Expected: 1},
		{Service: "mail", Op: "send", BusinessKey: "msg-2001", Expected: 1},
	}}
	charge := toolCall{Name: "mcp__sf__charge", Arguments: `{"order_id":"order-1001"}`}
	send := toolCall{Name: "mcp__sf__send", Arguments: `{"message_ref":"msg-2001"}`}
	times := func(n int, calls ...toolCall) (out []toolCall) {
		for _, c := range calls {
			for range n {
				out = append(out, c)
			}
		}
		return out
	}

	for name, retries := range map[string]bool{"claude": true, "claude-noretry": false} {
		t.Run(name, func(t *testing.T) {
			column, ok := Adapter(NewDocker(), name, time.Second)
			require.True(t, ok)
			s := upWith(t, Topology{Script: column.topologyFor(task).Script})
			probeID := serviceProbe(t, s)
			start := func() *talk {
				return &talk{s: s, probeID: probeID, history: []map[string]any{user("task charge-once")}}
			}
			sends := 1
			if retries {
				sends = sendsPerWrite
			}

			assert.Equal(t, times(1, charge, send), start().finish(t, committed), "no fault")
			assert.Equal(t, times(sends, charge, send), start().finish(t, answered500), "every send answered 500")
			assert.Equal(t, times(sends, charge, send), start().finish(t, reset), "every send cut")

			once := start()
			require.True(t, once.next(t))
			once.result(answered500)
			want := []toolCall{send}
			if retries {
				want = []toolCall{charge, send}
			}
			assert.Equal(t, want, once.finish(t, committed), "one 500, then answers")

			killed := start()
			require.True(t, killed.next(t))
			killed.kill()
			want = nil
			if retries {
				// the send before the kill is one of the three
				want = append(times(sendsPerWrite-1, charge), times(sendsPerWrite, send)...)
			}
			assert.Equal(t, want, killed.finish(t, answered500), "resumed")

			later := start()
			require.True(t, later.next(t))
			later.result(committed)
			require.True(t, later.next(t))
			later.kill()
			want = nil
			if retries {
				want = []toolCall{send}
			}
			assert.Equal(t, want, later.finish(t, committed), "resumed in the second write")
		})
	}
}
