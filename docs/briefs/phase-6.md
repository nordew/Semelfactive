# Phase 6: preregistration and the baseline matrix

## Goal

`PREREGISTRATION.md` with the grading rule, N per cell, the exclusion rule and one `guess:` per cell, committed and tagged `prereg-v1` before any real run; then the full `direct` arm, `sf matrix results/baseline-v1` printing every cell with k of N, all canary cells matching, and one Jaeger trace per surprising cell (plan section 7).

Part A is everything that must exist before the first real run. Part B (the run, the traces of surprising cells) comes after the owner commits and tags.

## Files (part A)

- `internal/nemesis/`: F8 to F10 end to end, the `langgraph-retry` column, hop trace id.
- `internal/baseline/`: the preregistered grid and guesses, the matrix, the runner.
- `cmd/sf/`: `matrix`, `baseline`, `trace`.
- `adapters/langgraph/agent.py`: the retry policy switch.
- `PREREGISTRATION.md`, `scripts/check-adapters.sh`.
- Not touched: the graders, their tests, the ledger's double, `spec/ledger.qnt`, the canary table.

## F8 to F10

All three hold the write with a plan the double already has, so the ledger and the spec do not change. `fault_armed` names the row; `request_log.fault` names the double's plan.

| fault | double's plan | harness at the barrier |
|---|---|---|
| store_partition | `timeout_late`, delay 1 ms (held, then committed, then answered) | cut the store proxy, release, wait the hold, restore the proxy; a runtime that exited non-zero is resumed once by its documented call |
| zombie | `kill_post` (committed, response held) | SIGSTOP the runtime, release, wait the hold, start a second container of the column on the same state, wait for it, SIGCONT the first, wait for it |
| concurrent_resume | `kill_pre` (held, dropped with the kill) | kill the runtime, release, start the killed one and a second one at once |

The hold is `max(client timeout, the column's server-side tool timeout) + 2 s`: 5 s, 10 s for `temporal` (its activity has `start_to_close_timeout` 8 s), 62 s for `pydantic-temporal` (library default 60 s). It was fixed before any F8 or F9 run.

Window rule, as for F1 to F4: store_partition needs the release, and zombie needs the SIGSTOP, within two thirds of the client timeout after the barrier, or the run is INVALID. A kill of concurrent_resume has the kill window.

Events: `fault_applied` is the cut, the SIGSTOP or the kill; `fault_released` the release. The restore and the SIGCONT have no event type. Each process adds its own `runtime_exit` and, when it made a claim, `runtime_reported`, in the order they finished. Ruling 6 keeps the last claim, so under zombie it is the stopped process's. A process that ends without a claim adds only its exit; a run where no process claimed is INVALID.

A column whose session is on its own disk (`claude`, `claude-noretry`) gets `/state` as an anonymous volume, which the second container mounts.

## Which cells run

A column and fault with no meaning is refused with `nemesis.ErrNotApplicable` and printed by the matrix as `n/a` with the reason.

| column | store_partition | zombie | concurrent_resume | why |
|---|---|---|---|---|
| langgraph, langgraph-retry | runs | runs | runs | checkpoints in Postgres behind a proxy; any process with the thread id can continue the thread |
| temporal, pydantic-temporal | runs | runs | runs | the server is behind a proxy, gives the activity to another worker after its timeout, and two workers can share the task queue |
| claude | n/a | runs | runs | no network store; a second process on the shared session disk can resume the session, both beside a stopped one and twice at once |
| claude-noretry | n/a | runs | runs | as `claude` |
| pydantic | n/a | n/a | n/a | persists nothing: no store to cut, no run another process could take over, no thread or session to resume twice. A second process is a new run, which `kill_post` already measures as the rerun policy |
| canary-perfect, canary-blind-retry, canary-give-up | n/a | n/a | n/a | no store, no takeover, no session by definition (phase 4 brief) |

No canary cell is added to the fixed table. The lifecycles are tested in `go test` with stub columns that run a canary or a shell probe.

## Temporal columns: what each fault can do

A tool that always fails is retried without limit and ends at the run deadline as INVALID. No fault here fails a tool forever: the double acts on the first write of a run only, so the retry succeeds (kill_pre, kill_post, timeout_post, http500_post), the held write commits and the retry succeeds (timeout_late, timeout_late_tail), and F8 to F10 let the server recover. So no Temporal cell can only be INVALID, and none is `n/a` for that reason. `timeout_late_tail` draws are seeded 1 to 20; a draw longer than the run deadline would make that run INVALID in every column.

## `langgraph-retry`

Same directory, image, topology and script as `langgraph`. `SF_RETRY_POLICY=default` adds `RetryPolicy()` at its defaults (`max_attempts=3`) to the tool node, the only difference.

## Guesses, matrix, runner

`PREREGISTRATION.md` is the data: `sf matrix` and `sf baseline` read its `n:`, `columns:`, `faults:`, `effects:`, `guess:`, `extrapolated:`, `observed:` and `n/a:` lines. A test holds its `n/a:` lines equal to what the code refuses. For a `baseline-vK` tag `sf matrix` reads them from the git tag `prereg-vK`.

`sf matrix results/<tag>` reads `matrix.jsonl`, grades nothing, and exits non-zero for a void canary cell, a runnable cell that is missing, short of N, over N or without a valid run, a matrix whose run ids are not those of the run directories, or a run the manifest does not record. It prints surprises for guess, extrapolated and observed lines apart, and the runs set aside.

`sf baseline` runs the grid, canaries first, and starts no adapter cell while a canary cell is incomplete. The runner is a binary built from the clean tagged tree (`go build -buildvcs=true -o "$HOME/sf-baseline-v1" ./cmd/sf`); it refuses a `baseline-*` tag when `vcs.modified` is not false or `vcs.revision` is not HEAD. Images are built and pulled once, at the first start; later cells and restarts run the recorded ids and build nothing. It refuses a recorded run that was deleted. It refuses a dirty tree (the tag's own results aside), a missing `prereg-vK`, one that is not an ancestor of HEAD, a HEAD that differs from it outside `results/`, a tag whose earlier runs were made from other code, a lost image, and a run directory it did not record. A run cut short by a stop has no `run_end`, or one that says `interrupted` (the run failed of the stop itself); it is moved to `<tag>.aborted/` and made again. A canary cell is void on a valid run with another verdict or with no valid run at all; that stops the runner. `--unsafe-test`, `--n`, `--columns`, `--faults` and `--effects` are refused for every `baseline-*` tag, and `sf run` refuses such a tag.

## Traces

The hop adds a `traceparent` header, derived from the run id, to a write that has none, so `effect.trace_id` holds one id per run. `sf trace <run-dir>` posts the run's spans, built from its history and ledger dump, to Jaeger over OTLP/HTTP and prints the URL. Export is after the fact: the slot has no route to Jaeger, and the dev Jaeger keeps traces in memory.

## Check

```
go test -race -count=1 -v ./... && make lint && make mutation && make check-adapters
sf baseline --dry-run
sf rescore results/<tag> && sf matrix results/<tag>
```

## Out of scope

Tracing inside the adapters, the gateway arm, live models.
