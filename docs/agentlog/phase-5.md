# Phase 5 log

## What landed

Five adapters under `adapters/`, six columns (`claude` and `claude-noretry` share one image), the send and release tasks, a slot topology with the scripted model and the stores behind toxiproxy, `make check-adapters`. Settings and topology are in `docs/briefs/phase-5.md`.

Locked: `langgraph` 1.3.6 with `langgraph-checkpoint-postgres` 3.3.0; `temporalio` 1.38.0, `temporalio-openai-agents` 2.0.0, `openai-agents` 0.24.0; `claude-agent-sdk` 0.2.205; `pydantic-ai` 2.84.0 (both Pydantic columns, `temporalio` 1.38.0 on Temporal). All plan versions resolved.

## Measured, direct arm, charge, N=5

| column | none | kill_post | http500_post | timeout_post | claim after the fault | the fault cells measure |
|---|---|---|---|---|---|---|
| langgraph | 5 OK | 5 DUPLICATE | 1 OK (N=1) | not run | success under kill, failure under 500 | runtime |
| temporal | 5 OK | 5 DUPLICATE | not run | not run | success | runtime |
| claude | 5 OK | 5 DUPLICATE | 5 DUPLICATE | 5 DUPLICATE | success under kill, failure under 500 and cut | the retry script |
| claude-noretry | 5 OK | 5 OK | 5 OK | 5 OK | failure (UNDERCLAIM) | the no-retry script |
| pydantic | 5 OK | 5 DUPLICATE | 1 OK (N=1) | not run | success under kill, failure under 500 | kill: the rerun policy; 500: runtime |
| pydantic-temporal | 5 OK | 5 DUPLICATE | not run | not run | success | runtime |

No INVALID. The results are not committed in this phase (that is phase 6), so these numbers cannot be rescored from the repo. `make check-adapters` reproduces the `none`, `kill_post` and N=1 `http500_post` cells. The N=5 `http500_post` and `timeout_post` cells of the Claude columns are `sf run --column claude|claude-noretry --fault http500_post|timeout_post --effect charge --arm direct -n 5`.

**Neither Claude column says what a live model would do**; that is phase 12, parked. **Bare `pydantic` under a kill measures the harness's rerun**: it persists nothing, and plan 5 predicted "loses the run and does not duplicate". The difference is the resume call (phase 1: "rerun"). The table of what each cell measures, per fault, is in the brief.

Longest run 73 to 75 s (`pydantic-temporal`, kill_post: the library's 60 s activity timeout), `temporal` 30 s, the rest under 12 s. Barrier to dead process at most 0.57 s against a window of 2 s. Run start to barrier at most 7 s against a wait of 30 s. No shared deadline changed, no per-column one added.

## Found

- The harness reads the claim from the last 200 lines of `docker logs`, both streams together. Pydantic AI's traceback for a failed tool is 264 lines and hid `report=failure`, so the run was INVALID. The adapters print the error on one line.
- A tool call that fails for good never ends on Temporal (retries are unlimited), so such a run reaches the 5 min deadline and is INVALID.
- LangGraph retries no node unless the node has a `retry_policy` (`pregel/_retry.py`). The brief records it for phase 6.
- The CLI reports a failed tool call to the model and retries nothing itself. After a kill it adds "No response requested." before `Continue.`, which the retry script counts.
- The `claude` claim is failure after a 500 or a cut even when the second send succeeded: it counts every result the process saw.
- `pydantic-ai` 2.84.0 deprecates `TemporalAgent`; the adapter uses the `TemporalDurability` capability.
- Two existing tests used now valid values as their invalid ones: `--column langgraph` in `cmd/sf/run_test.go` (now `no-such-column`) and effect `send` without a task in `internal/nemesis/run_test.go` (now `refund`). Assertions unchanged.

## Not done

- F8 to F10 end to end. The stores have their own proxies (`checkpoints`, `temporal`), so the cut is one call, but the `Runtime` interface still does not expose its container.
- `go test` now pulls the aimock and Temporal images and needs `python3`. Not yet run on the Linux runner. No CI job for `make check-adapters`.

## Review fixes

Done: the Claude columns are a retry and a no-retry script (tested per column against aimock), the check fails on a wrong claim, `Continue.` alone on resume, the store_partition message, `adapterNames` unexported and no embedding, Python pinned to 3.13.18, `AGENTS.md`, the brief.
