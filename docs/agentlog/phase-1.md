# Phase 1 log

No blocker. One no (Claude, resume at the bare barrier) with a fallback that was run. Commands are `spike/run.sh <runtime> ...`; counts come from `spike/run.sh <runtime> count` over `spike/results/<runtime>/*.jsonl`. Result paths below are under `spike/results/`.

| Question | LangGraph | Temporal + Agents SDK | Claude Agent SDK | Pydantic AI bare |
|---|---|---|---|---|
| 1. aimock drives one tool call (`aimock`) | yes | yes | yes | yes |
| 2. kill lands, `kill_post` / `kill_pre` (`kill 50 <position>`) | yes, 50/50, 50/50 | yes, 50/50, 50/50 | yes, 50/50, 50/50 | yes, 50/50, 50/50 |
| 3. resume finishes (same command) | yes, 100/100 | yes, 100/100 | **no**: 2/50 and 0/50. With the fallback 50/50, 50/50 | yes by rerun, 100/100 |
| 4. identity reaches the tool (`identity`) | yes | yes | yes, no attempt field | yes |

Claude's fallback and identity commands, all gated on the transcript:

```
SF_KILL_AFTER=transcript spike/run.sh claude kill 50 kill_post
SF_KILL_AFTER=transcript spike/run.sh claude kill 50 kill_pre
SF_KILL_AFTER=transcript spike/run.sh claude identity
```

The 50-run files (`kill_{pre,post}.jsonl`, `kill_{pre,post}_transcript.jsonl`) and `delay_sweep.jsonl` were made by the harness before review: it did not read the records just before `docker kill`, and its rows carry no fixture or body. In all 500 kill rows `client_gone_at` is within 10 ms of container death (-7.6 to +0.9 ms). The reviewed harness, which requires no `client_gone_at` before the kill and one after, was run 3 times per runtime (`kill_post_1798469026`, temporal `_1798469027`, claude `kill_post_transcript_1798469026`): 12/12 landed and resumed, and the resumed tool body equalled the first in all 12. Its negative run, a fixture that never calls the tool, gave `invalid: barrier: 408` and not landed (`pydantic/kill_post_1798469106.jsonl`); a forced transcript timeout gave two `invalid` rows, the loop went on and no container was left (`pydantic/kill_post_transcript_1798469119.jsonl`).

## Q3: what resume did

| Runtime | Documented call | Tool requests / commits, `kill_post` | `kill_pre` |
|---|---|---|---|
| LangGraph | `graph.invoke(None, {"configurable": {"thread_id": id}}, durability="sync")` | 2 / 2 | 2 / 1 |
| Temporal | start a worker on the same task queue, `client.get_workflow_handle(id).result()` | 2 / 2 | 2 / 1 |
| Claude, transcript gate | `query(prompt="Continue.", options=ClaudeAgentOptions(resume=session_id))` | 2 / 2 | 2 / 1 |
| Pydantic AI | `agent.run_sync(prompt)` again, a new run with no memory of the first | 2 / 2 | 2 / 1 |

Claude: the barrier is reached before the CLI has written the conversation to disk. In a captured bare-barrier kill the session file held two lines, `api-request-route` and `call-started`, with no user message and no `tool_use` (`claude/evidence/resume-1798469185.transcript.jsonl`), and resume failed with `No conversation found with session ID` (`.log` beside it, row in `claude/resume_1798469188.json`). `sweep 5` (results in `claude/delay_sweep.jsonl`): 0/5 resumed with no wait, 5/5 at each of 0.05, 0.1, 0.2, 0.5, 1 and 3 s.

Fallback for phase 4: for this column the barrier is "double holds the request AND the session JSONL holds the `tool_use` id". The harness reads the file from outside, so there is still no hook in the runtime and no guessed delay. The bare-barrier outcome is real behaviour too; phase 6 has to decide how to report it.

The CLI does not re-send the call itself. On resume it hands the model a synthetic result, "Tool call interrupted ... its outcome is unknown. Check whether it took effect before relying on it or running it again." Whether the call is made again is the model's choice, and what a real model does here is undetermined. Both choices are scripted: `claude.json` calls again on "Continue." (2 requests), `claude-noretry.json` answers in text (1 request). `SF_FIXTURE=claude-noretry.json SF_KILL_AFTER=transcript spike/run.sh claude resume`, row in `claude/resume_1798469192.json`, the history the model saw in `claude/resume_1798469192.journal.json`. **The Claude column of a scripted matrix measures the script.** It needs a decision before phase 6 (live arm, or both scripts reported).

## Q4: header sources

Values from one kill and resume are in `spike/identity/`. Stability was the same in every resumed row.

| Runtime | Sf-Scope | Sf-Step | Sf-Attempt | Across resume |
|---|---|---|---|---|
| LangGraph | `runtime.config["configurable"]["thread_id"]` | `runtime.tool_call_id` | `runtime.execution_info.node_attempt` | scope and step stable, attempt stays 1 |
| Temporal | `activity.info().workflow_id` | `.activity_id` (`"2"`, a per-workflow sequence) | `.attempt` | scope and step stable, attempt 1 then 2 |
| Claude | hook input `session_id` | hook `tool_use_id` | none | scope stable, step new |
| Pydantic AI | `ctx.run_id` | `ctx.tool_call_id` | `ctx.retry` | scope and step new |

`Sf-Epoch` (uuid minted per process) changes everywhere, as intended.

Fallback for Pydantic AI scope: `run_sync(..., run_id=id)`. `SF_PIN_RUN_ID=1 spike/run.sh pydantic identity` keeps the scope (`identity/pydantic-pinned.json`); the step is still new, so the semantic rule of 6.7 applies.

Claude ids reach the tool only through `PreToolUse` `updatedInput`, which adds two fields to the tool input. An SDK MCP handler gets nothing else.

## What later phases need

- Fixtures: `{"match": {"userMessage": "SPIKE-CHARGE", "hasToolResult": false}, "response": {"toolCalls": [{"name": "charge", "arguments": "<json string>"}]}}` plus a `hasToolResult: true` text reply. `hasToolResult` looks at the current turn only. Run aimock with `--strict`. Leave the call `id` out so each response gets a new one. Claude's tool name is `mcp__<server>__<tool>`. Journal: `GET /__aimock/journal`.
- Endpoints used: LangGraph `/v1/chat/completions`, Temporal and Pydantic AI `/v1/responses`, Claude `/v1/messages?beta=true`.
- Env: `OPENAI_BASE_URL=http://aimock:4010/v1`, `OPENAI_API_KEY=dummy`, `OPENAI_AGENTS_DISABLE_TRACING=1`; `ANTHROPIC_BASE_URL=http://aimock:4010` (no `/v1`), dummy `ANTHROPIC_API_KEY`, `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, `HOME` on a volume.
- No route out: all runtimes sit on an `internal: true` network. `spike/run.sh claude offline` (`claude/offline_1798469104.json`): from the Claude app container api.anthropic.com, 1.1.1.1:443, `host.docker.internal` and its IP are all unreachable, with a listener open on the Mac loopback; a container on the routed network reaches the last three. The Mac host was not reachable from the runtime.
- Temporal: `import httpx` needs `workflow.unsafe.imports_passed_through()`. `activity_as_tool` needs a timeout; `start_to_close_timeout=8s` here, retry policy left at default. One kill iteration took about 23 s, which matters for the phase 6 run time estimate.
- Versions: all pinned ones exist. Locks resolved `openai-agents` 0.24.0, `langgraph-checkpoint-postgres` 3.3.0, Claude CLI 2.1.358 (bundled). Temporal dev server image `temporalio/temporal:1.11.0`.

## Plan claims

- Section 11, confirmed: LangGraph `ToolRuntime`, Pydantic AI `RunContext.tool_call_id` and `run_id`, Claude `PreToolUse` `updatedInput`, Temporal activity attempt; model activities 60 s start-to-close with `retry_policy=None` and `activity_as_tool` retry `None` (read in the installed source); `ScriptedModel` exists in 0.24.0 (`agents/testing/model.py`).
- Section 5 guesses contradicted: bare Pydantic AI does duplicate when "resume" means rerun. The Claude guess (duplicates on kill-after-commit) is neither confirmed nor refuted: the CLI does not re-send, and the model's choice is undetermined.
- Section 6.7: `session_id` survived resume in every successful run; the weak id is `tool_use_id`.
- Not checked: LangGraph default durability, node retry policy (none was set), F2 on Claude with the CLI child killed but the parent alive (the whole container was killed). LangGraph `node_attempt` was only ever 1 and Pydantic AI `retry` only 0, so nothing shows that either counts retries.

## Failed on the way

- Temporal workflow validation failed on the `httpx` import inside the sandbox.
- Claude resume failed at the bare barrier (above). The first single run showed it; the sweep found the cause.

## Checks

`make lint` and `make test` pass. The double's tests failed under each deliberate break: commit on `kill_pre`, no hold, no `close(p.release)`, wrong barrier timeout and arm status, and each of the 400 paths.
