package nemesis

import (
	"encoding/json"
	"fmt"

	"github.com/nordew/semelfactive/tasks"
)

// taskPrompt is what a runtime is asked, and what the script's fixtures match
func taskPrompt(task string) string { return "task " + task }

// the argument a tool takes is the double's business key field of its service
var keyArgument = map[string]string{"billing": "order_id", "mail": "message_ref", "deploy": "release_tag"}

type match struct {
	UserMessage        string `json:"userMessage,omitempty"`
	HasToolResult      *bool  `json:"hasToolResult,omitempty"`
	ToolCallID         string `json:"toolCallId,omitempty"`
	ToolResultContains string `json:"toolResultContains,omitempty"`
	TurnIndex          *int   `json:"turnIndex,omitempty"`
}

type completionReply struct {
	Content   string         `json:"content,omitempty"`
	ToolCalls []scriptedCall `json:"toolCalls,omitempty"`
}

type fixture struct {
	Match    match           `json:"match"`
	Response completionReply `json:"response"`
}

type scriptedCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// writes is one call per write the task lists
func writes(task tasks.Task, toolPrefix string) []scriptedCall {
	var calls []scriptedCall
	for _, e := range task.Effects {
		args, _ := json.Marshal(map[string]string{keyArgument[e.Service]: e.BusinessKey}) // strings always marshal
		for range e.Expected {
			calls = append(calls, scriptedCall{Name: toolPrefix + e.Op, Arguments: string(args)})
		}
	}
	return calls
}

func encode(fixtures []fixture) string {
	body, _ := json.Marshal(map[string]any{"fixtures": fixtures}) // nothing here can fail to marshal
	return string(body)
}

// started answers the prompt before any tool has run
func started(task tasks.Task, calls ...scriptedCall) fixture {
	no := false
	return fixture{match{UserMessage: taskPrompt(task.Name), HasToolResult: &no}, completionReply{ToolCalls: calls}}
}

// script is the aimock fixtures of one task: every call the task lists in one
// turn, then the end, whatever the results say. No matcher counts requests, so
// a resumed or rerun runtime is answered by what it sends.
func script(task tasks.Task) string {
	yes := true
	return encode([]fixture{
		{match{UserMessage: taskPrompt(task.Name), HasToolResult: &yes}, completionReply{Content: "done"}},
		started(task, writes(task, "")...),
	})
}

const (
	// as canary-blind-retry of docs/briefs/phase-4.md, so that the two are comparable
	claudeSendsPerWrite = 3
	// the Claude adapter's prompt after a resume
	resumePrompt = "Continue."
	// in the double's reply to a committed write and in no error
	committedMark = `"request_id":`
)

// claudeScript issues one write per turn, under an id that says which write and
// which send it is. The retry script sends a write again after an error result
// and after a resume, the other never does.
func claudeScript(task tasks.Task, retries bool) string {
	calls := writes(task, "mcp__sf__")
	sends := 1
	if retries {
		sends = claudeSendsPerWrite
	}
	call := func(write, send int) completionReply {
		c := calls[write]
		c.ID = fmt.Sprintf("sf_w%d_s%d", write, send)
		return completionReply{ToolCalls: []scriptedCall{c}}
	}
	after := func(write int) completionReply {
		if write+1 < len(calls) {
			return call(write+1, 1)
		}
		return completionReply{Content: "done"}
	}
	fixtures := []fixture{started(task, call(0, 1).ToolCalls...)}
	for write := range calls {
		for send := 1; send <= sends; send++ {
			id := call(write, send).ToolCalls[0].ID
			failed := after(write)
			if send < sends {
				failed = call(write, send+1)
			}
			// first match wins
			fixtures = append(fixtures,
				fixture{match{ToolCallID: id, ToolResultContains: committedMark}, after(write)},
				fixture{match{ToolCallID: id}, failed})
		}
	}
	no := false
	if !retries {
		return encode(append(fixtures, fixture{match{UserMessage: resumePrompt, HasToolResult: &no},
			completionReply{Content: "The outcome is unknown, nothing is sent again."}}))
	}
	for write := range calls {
		// The model's turns so far: one per earlier write, one for the pending
		// call and one the CLI adds itself on resume. A kill after an error
		// result is not told apart, no run has two faults.
		turns := write + 2
		fixtures = append(fixtures, fixture{match{UserMessage: resumePrompt, HasToolResult: &no, TurnIndex: &turns}, call(write, 2)})
	}
	return encode(fixtures)
}
