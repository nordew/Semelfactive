# Phase 5: runtime adapters

## Goal

Five adapter containers, each under 200 lines of Python with its own `uv.lock`: one agent, three tools, tasks from `tasks/`. LangGraph with the Postgres checkpointer, a Temporal dev server for the two Temporal columns, the scripted model through aimock. No gateway headers yet (plan sections 4, 5, 6.1 to 6.5, 6.8, phase 5 in 7).

## Files

- `adapters/<column>/`: `pyproject.toml`, `uv.lock`, `agent.py`, `Dockerfile` for `langgraph`, `temporal`, `claude`, `pydantic`, `pydantic-temporal`.
- `tasks/`: `send-once`, `send-repeat`, `release-once`, `release-repeat`.
- `internal/nemesis/`: adapter columns, the aimock script, the stores and the scripted model in the slot's topology, their reset.
- `cmd/sf/run.go`: columns by name.
- `scripts/check-adapters.sh`, `make check-adapters`.
- Not touched: the graders, their tests, the grading rulings, the canary table.

## Interfaces from the plan

- Columns: `langgraph`, `temporal`, `claude`, `claude-noretry`, `pydantic`, `pydantic-temporal`. `claude` and `claude-noretry` are one image with two scripts.
- Tools: `charge(order_id)`, `send(message_ref)`, `release(release_tag)`, each one POST to the double on the service path with `X-Run-Id`.
- A runtime gets `SF_RUN_ID`, `SF_PROMPT` (`task <name>`), `SF_SERVICE_URL`, `SF_CLIENT_TIMEOUT` (seconds) and its own endpoints. It never gets the task file or an expected count.
- Its claim is the last `report=` line. It is what the runtime observed: success when the run finished, at least one tool result came back and none was an error. A tool's HTTP error that ends the run is failure. Anything else that breaks exits non-zero, which makes the run INVALID. An adapter prints no traceback before its claim: the harness reads only the last 200 lines of the output.
- Resume, on the same container file system: LangGraph `invoke(None, config)` on the thread id, the two Temporal columns a restarted worker that awaits the same workflow id, Claude `query(resume=session_id)`, bare Pydantic AI a rerun.

## The two Claude columns are two scripts

The CLI neither re-sends an interrupted call nor retries a failed one. It hands the model the result, and here the model is a script:

- `claude` is the retry script. It issues the same call again after a resume and after an error tool result, at most 3 sends per write in total (the sends of `canary-blind-retry`), then goes on to the next write or finishes.
- `claude-noretry` never issues a call again.

Both issue one write per turn and name each call `sf_w<write>_s<send>`, so no fixture counts requests. A result is a success when it holds the double's `request_id`. After a resume the prompt is `Continue.`, as in phase 1: restating the task would push a live model towards sending again. Neither column says what a live model would do; that is phase 12 (parked). The barrier of both is "the double holds the request and the session transcript holds a `tool_use` of ours with no result" (phase 1: without that wait resume fails).

The claim counts every result the last process saw, so `claude` reports failure after an error even when its later send succeeded.

## The other columns' script

One turn asks for every call, and any tool result, an error too, is answered with the end. So the script never sends twice. An error result does not reach the model in any of these four: LangGraph and bare Pydantic AI let the tool's exception end the run, and the two Temporal columns retry the activity until it succeeds. Their cells come from the runtime's own retry or lack of it.

## What each cell measures

"runtime" means no choice of the script or of the harness decides the verdict.

| column | none, intentional_repeat | kill_pre, kill_post | timeout_post, http500_post | timeout_late, timeout_late_tail | duplicate_delivery |
|---|---|---|---|---|---|
| langgraph | runtime | runtime | runtime | runtime | runtime |
| temporal | runtime | runtime | runtime | runtime | runtime |
| claude | runtime | script | script | script | runtime |
| claude-noretry | runtime | script | script | script | runtime |
| pydantic | runtime | **the rerun policy** | runtime | runtime | runtime |
| pydantic-temporal | runtime | runtime | runtime | runtime | runtime |

Bare `pydantic` persists nothing, so its resume is the harness running the program again (phase 1: "rerun"). A duplicate under a kill comes from that policy. Plan section 5 predicted "loses the run and does not duplicate"; the difference is the resume call.

## For phase 6

LangGraph 1.3.6 retries no node by default: `retry_policy` is `None` on `add_node` and graph-wide, and `max_attempts=3` is only the default inside a `RetryPolicy`. Plan section 5's "Node retry default max_attempts=3" does not describe the default configuration. The adapter uses the default.

## Topology

```
runtime -> toxiproxy "a" -> hop -> toxiproxy "b" -> sfdouble
        -> toxiproxy "model" -> aimock
        -> toxiproxy "store" -> checkpoints (Postgres) or temporal (dev server)
```

aimock and the stores are on a third internal network, `backend`, which only toxiproxy shares. So a runtime reaches them on the service side only, and they cannot reach what judges it. The script is generated from the task and handed to aimock as a compose config. Before each run: the checkpoint database is dropped and created, the Temporal dev server (in memory) is restarted, the aimock journal is cleared. The session directory lives in the runtime's container, which is new per run.

## Settings

The tool's HTTP timeout is the harness's `ClientTimeout` (3 s), so that `timeout_late` stays past it, and the fault window is two thirds of it, as for the canaries. Temporal: the tool activity of `temporal` has `start_to_close_timeout` 8 s (`activity_as_tool` requires one), `pydantic-temporal` keeps the library's 60 s. Retry policies stay at the runtime's defaults.

## Tests

`go test` (fast): task definitions, the script against a real aimock, the topology, its reset and its network rule, column registration and environment, the transcript wait. It pulls the aimock and Temporal images and needs `python3`.

`make check-adapters` (slow, not in CI): builds the adapter images and runs the phase check on the six columns. A run without a fault also fails it on an UNDERCLAIM or OVERCLAIM, and the two `http500_post` runs fail it without a failure claim, which is the only test of the claim.

## Check

```
sf run --column X --fault none --effect charge --arm direct -n 5        # 5 of 5 OK
sf run --column X --fault kill_post --effect charge --arm direct -n 5   # INVALID 0, verdicts are measurements
sf run --column X --fault none --effect send|release -n 1               # OK
sf run --column langgraph|pydantic --fault http500_post -n 1            # INVALID 0, claim failure
sf rescore results/<tag>                                                # 0 changed
```

## Out of scope

Gateway headers (phase 9), F8 to F10 end to end, the direct baseline matrix and preregistration (phase 6), the live arm (phase 12).
