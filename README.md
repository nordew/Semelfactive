# Semelfactive

An agent calls `charge(order-1001)`. The API commits the charge, and then the process dies, or the answer times out, or a proxy delivers the request twice. Semelfactive makes each of those happen on purpose to LangGraph, Temporal with the OpenAI Agents SDK, the Claude Agent SDK and Pydantic AI, and counts how many charges are in the ledger afterwards.

The name is the grammar term for a verb that happens exactly once.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/img/rig-dark.svg">
  <img src="docs/img/rig-light.svg" alt="One run: a scripted model drives an agent runtime, its tool call passes a hop and toxiproxy to a double that writes one ledger row per effect. sf run injects the fault, sf grade counts the rows.">
</picture>

The API under test is a double (`sfdouble`) with three writes, `charge`, `send` and `release`, and no idempotency keys. Each committed write is one row in Postgres. A task file says how many rows a key should end with, the runtime never sees that file, and the verdict is the row count against it: `OK`, `DUPLICATE`, `LOST`, or `INVALID` when the fault did not land.

## Results

`baseline-v1`: 7 runtime columns and 3 controls, 12 faults, 3 effects, 20 runs per cell, 6,360 runs. The predictions were committed and tagged `prereg-v1` before the first run.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/img/matrix-dark.svg">
  <img src="docs/img/matrix-light.svg" alt="Verdict of every column under every fault, 60 runs per cell. Printed in full by: sf matrix results/baseline-v1">
</picture>

Of the 4,740 runtime runs, 2,165 are `OK`, 2,410 `DUPLICATE`, 120 `LOST` and 45 `INVALID`.

- **A kill after the commit duplicates in every runtime that resumes.** `kill_post` is `DUPLICATE` in six of seven columns. The seventh, `claude-noretry`, never sends a call again and pays for it under `kill_pre`, where the effect is lost 60 of 60 times.
- **A retry policy turns a lost answer into a second charge.** With `RetryPolicy()` on the tool node LangGraph duplicates under every timeout and 500. Without it the count stays right and the run reports failure for a charge that happened.
- **Durable execution does not help here.** Both Temporal columns duplicate under all four timeout and 500 faults: the activity is retried and the API has nothing to deduplicate on.
- **The runtime usually does not know.** 2,118 runs reported success with a verdict other than `OK`.
- **`duplicate_delivery` beats every client**, the correct control included. When the network copies a request after it was sent, only the server side can stop the second effect.

What these numbers do not cover. Both Claude columns run a scripted model, so under a fault they show what a retry script and a no-retry script do, and say nothing about a live model. A cell of 20 of 20 has a Wilson interval of [0.839, 1.000]. Every run is the direct arm: the gateway that is meant to stop these duplicates, `sfgate`, is a stub today.

## Run it

Needs Go 1.27.5, a docker daemon and `python3`.

```sh
make up      # the stack, every port on 127.0.0.1
make test    # go test -race ./..., a few minutes, builds images on first run

# one cell: a client that retries blindly, answer cut after the commit
go run ./cmd/sf run --column canary-blind-retry --fault timeout_post --effect charge -n 3 --tag try
# cell canary-blind-retry timeout_post charge direct: 3 runs, INVALID 0, ... DUPLICATE 3 of 3 [0.439, 1.000]

# regrade the committed baseline from its raw histories and ledger dumps
go run ./cmd/sf matrix results/baseline-v1
```

`sf run` writes to `results/<tag>/`, one directory per run with `history.jsonl`, `requests.jsonl` and `effects.jsonl`. Three canary runs take about 15 seconds once the images exist. `sf grade <run-dir>` grades one run, `sf trace <run-dir>` exports it to the Jaeger at `127.0.0.1:16686`, and `make down` removes the stack and its data.

## Columns

| column | what runs | pinned |
|---|---|---|
| `langgraph` | LangGraph, Postgres checkpointer, defaults | `langgraph` 1.3.6 |
| `langgraph-retry` | the same with `RetryPolicy()` on the tool node | |
| `temporal` | OpenAI Agents SDK on a Temporal workflow | `temporalio` 1.38.0, `openai-agents` 0.24.0 |
| `pydantic` | Pydantic AI, nothing persisted | `pydantic-ai` 2.84.0 |
| `pydantic-temporal` | Pydantic AI on Temporal | `pydantic-ai` 2.84.0, `temporalio` 1.38.0 |
| `claude` | Claude Agent SDK, scripted model that sends a failed call again | `claude-agent-sdk` 0.2.205 |
| `claude-noretry` | the same, script never sends a call twice | |
| `canary-*` | three Go clients with a fixed answer per cell; a wrong one voids the whole tag | |

## Faults

| fault | what the harness does |
|---|---|
| `none` | nothing |
| `intentional_repeat` | nothing, and the task asks for the effect twice, so 2 is correct |
| `kill_pre` | kills the runtime while the write is held; the write is dropped |
| `kill_post` | kills the runtime after the commit, before the answer |
| `timeout_post` | commits, then closes the connection without an answer |
| `http500_post` | commits, then answers 500 |
| `timeout_late` | holds the write 4 s, past the 3 s client timeout, then commits it |
| `timeout_late_tail` | the same with a Pareto delay |
| `duplicate_delivery` | a hop in the path delivers the request twice |
| `store_partition` | cuts the checkpoint store or Temporal server while the write commits |
| `zombie` | stops the runtime after the commit, lets a second process take over, then wakes the first |
| `concurrent_resume` | kills before the commit, then resumes two processes at once |

## Read next

- [PREREGISTRATION.md](PREREGISTRATION.md): grading rule, exclusion rule, every guess, and what each cell measures.
- [HUMAN_WRITTEN.md](HUMAN_WRITTEN.md): who wrote the checker, and what stands in for hand-writing it.
- [docs/briefs](docs/briefs) and [docs/agentlog](docs/agentlog): one brief and one log per phase.
- [AGENTS.md](AGENTS.md): layout, commands and ports.
