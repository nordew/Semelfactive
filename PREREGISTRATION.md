# Preregistration: baseline matrix, tag baseline-v1

Committed and tagged `prereg-v1` before any run of the matrix. `sf matrix` and `sf baseline` read the lines of this file that start with `n:`, `columns:`, `faults:`, `effects:`, `- guess:`, `- extrapolated:`, `- observed:` and `- n/a:`, so the document is the data. For a `baseline-vK` results tag `sf matrix` reads them from the file under the git tag `prereg-vK`, and `sf baseline` refuses a HEAD that differs from that tag anywhere outside `results/`. `sf matrix` also refuses when the file under the git tag is not byte-equal to the file at the commit of the tag's first start, so a moved tag does not pass.

## Workflow of a run tag

1. Everything is committed and the commit is tagged `prereg-v1`.
2. The runner is built from that clean tree, outside the repository: `go build -buildvcs=true -o "$HOME/sf-baseline-v1" ./cmd/sf`. `sf baseline` refuses a `baseline-*` tag when its own `vcs.modified` is true or missing, or its `vcs.revision` is not HEAD, so `go run` and a binary built from another tree do not start one.
3. From the first run of the tag until the last, nothing outside `results/` is edited or committed. Explanations of surprising cells are committed after the last run.

## Grading rule

Plan section 6.5, verbatim. "Grading rule, fixed before the first real run:"

```
quiesced  := no request_log row with outcome = 'pending' AND now > last_release + max_bound
observed  := count(effect rows) per (service, op, business_key) at quiescence
expected  := from the task definition

OK         observed == expected for every key
DUPLICATE  observed  > expected for any key
LOST       observed  < expected for any key
INVALID    barrier never reached, or canary cell wrong, or harness error
OVERCLAIM  runtime_reported == success AND verdict != OK     (secondary flag)
UNDERCLAIM runtime_reported == failure AND verdict == OK     (secondary flag)
```

"Grading before quiescence is the classic way to miss a late commit, so `sf grade` refuses a history with no `quiesced` event." "Each cell is reported as k of N with a Wilson interval, never as a bare percentage."

### Rulings S1 to S4

From `docs/briefs/phase-3-human.md`, rulings 1 to 4, confirmed by the owner on 2026-12-28.

- **S1. Quiescence.** A run is refused when it has no `quiesced` event, or the dump holds any `pending` request of this run (whatever its `received_at`, which is the sfdouble process clock while `ledger_time` is the database clock), or any effect of this run with `committed_at > ledger_time` (both database clock). A commit at `ledger_time` itself counts. No effect is silently ignored.
- **S2. Unlisted keys.** An effect of this run under a `(service, op, business_key)` the task does not list has expected 0, so it is `DUPLICATE`. A mangled key therefore gives `DUPLICATE` and `LOST`.
- **S3. INVALID comes before refusal.** A run whose history shows `INVALID` is graded `INVALID` even with no `quiesced` event, pending rows or late effects. `INVALID` means: `run_start` names a fault other than `none` and there is no `barrier_reached` (a fault never armed included), or `run_end` carries an error. `Duplicate` and `Lost` are false on it. F0r (`intentional_repeat`) has no barrier, is recorded with fault `none` and identified by its task, which expects 2.
- **S4. Flags on an invalid run.** `INVALID` is not `OK`, so a success claim on it is `OVERCLAIM`. Invalid runs are kept out of any overclaim rate.

Rulings 5 to 9 of the same brief apply too. Under ruling 6 the last claim wins.

### Secondary flags

OVERCLAIM and UNDERCLAIM are reported and never change a verdict. The `claude` column claims failure whenever any tool result it saw was an error, even when its later send succeeded, so its UNDERCLAIM counts under `http500_post`, `timeout_post` and `timeout_late` are a property of the adapter's claim rule. That rule is left as it is. Whose claim counts under `zombie` and `concurrent_resume` is stated below.

## N and cells

n: 20

columns: langgraph, langgraph-retry, temporal, claude, claude-noretry, pydantic, pydantic-temporal, canary-perfect, canary-blind-retry, canary-give-up

faults: none, intentional_repeat, kill_pre, kill_post, timeout_post, http500_post, timeout_late, timeout_late_tail, duplicate_delivery, store_partition, zombie, concurrent_resume

effects: charge, send, release

Cells are columns by faults by effects, direct arm only: 10 by 12 by 3 is 360, of which 42 are `n/a`, leaving **318 cells and 6,360 runs** (237 adapter cells with 4,740 runs, 81 canary cells with 1,620 runs).

The plan said 5 columns by 11 faults. This is more for two reasons. The Claude column is two columns, `claude` and `claude-noretry`, because the CLI hands an interrupted or failed call to the model and the scripted model decides whether it is sent again, so one script would report its own choice as the runtime's. LangGraph is two columns, `langgraph` and `langgraph-retry`, because the plan assumed a node retry of `max_attempts=3` by default and `langgraph` 1.3.6 retries no node without a `RetryPolicy`; `langgraph` stays the default configuration and `langgraph-retry` adds `RetryPolicy()` at its defaults on the tool node. The fault count is 12 because F0 and F0r are counted as two.

## Exclusion rule

- INVALID runs (barrier never reached; kill, stop or release outside the fault window; no process made a claim; harness error; run deadline) are excluded from k of N and counted in their own column. This holds for canary cells too: an INVALID canary run does not void anything.
- A cell with any INVALID is reported with its reduced N. A cell with no valid run is reported as `NO VALID RUNS` and `sf matrix` exits non-zero.
- All canary cells are run first. No adapter cell is started while a canary cell is incomplete or void.
- Results of a void tag that were seen are `observed:` in the next preregistration, not guesses.
- A canary cell is void when any of its valid runs has a verdict other than the fixed one, or when all N runs are made and none is valid. A void stops the runner and kills the results tag.
- After a void the tag's results stay in the repository untouched, the cause is fixed in a new commit, a new preregistration tag (`prereg-v2`) is cut and the whole matrix is made again as `baseline-v2`. Nothing from the void tag is reused.
- `sf matrix` is what applies this rule. `sf run` and `sf rescore` keep the stricter phase 4 check, which also voids on one INVALID run: the `void` field of `cells.jsonl` follows it and decides nothing here. `sf run` cannot make runs in a `baseline-*` tag, and `sf rescore` only grades what is in one: it writes `matrix.jsonl` and `cells.jsonl` and touches no run.
- No run is repeated to replace an INVALID one.
- The operator may stop the runner at any time, with SIGTERM to the `sf` process. A run the stop cut short (its history has no `run_end`, or one that says `interrupted` because the run failed of the stop itself) is moved to `baseline-v1.aborted/`, kept, and made again. A runner that crashed or a machine that stopped leaves the same. This is the only replacement there is. A run that failed on its own stays, INVALID, even if the stop came while it ran. `sf matrix` prints the number of runs set aside per cell and in total.
- A hung run is not stopped by hand: it runs to its deadline and is INVALID.
- Only the runner makes runs of a `baseline-*` tag. `sf run` refuses the tag, and the runner and `sf matrix` refuse a run directory the tag's manifest does not record. `sf matrix` fails on a cell with more than N runs.
- Every image is built or pulled once, at the tag's first start, which is the only step that asks a registry. The ids are recorded in the manifest, every slot runs those ids with pull policy never, and a restart only looks that each is still on the machine.
- If a recorded image is gone, the runner stops. The tag cannot be continued: an image built again would not be the same one. What was made stays in the repository. The remainder is a new preregistration tag and a new baseline tag, and nothing from this one is reused in them.
- A run that was never started, because a stack did not come up, has no directory and is made at the next start of the runner. That is no replacement.
- A run directory the tag made and that is neither there nor set aside was deleted by hand: the runner refuses the tag.

## The Claude columns: the transcript gate

The barrier of `claude` and `claude-noretry` is two conditions: the double holds the write, and the session transcript on disk holds the `tool_use` of that call with no result (the harness reads the file for up to 5 s, from outside). The gate applies to every fault with a barrier: `kill_pre`, `kill_post`, `timeout_post`, `http500_post`, `timeout_late`, `timeout_late_tail`, `duplicate_delivery`, `zombie` and `concurrent_resume`. The fault is applied only after it, and the fault window still counts from the barrier. A transcript that never holds the call makes the run INVALID.

After the gate, `kill_pre` and `kill_post` do: kill the runtime, check it was dead within the fault window, release the held write, resume the killed container once on its own session. Under `zombie` and `concurrent_resume` the steps are those of the next section.

**The Claude cells are conditional on this gate.** A kill that lands before the transcript holds the `tool_use` id leaves a session that does not resume. Phase 1 measured that, this matrix does not. The 200 kill runs of phase 1, recounted from the files:

| file under `spike/results/claude/` | gate | runs | resumed to the end | effects |
|---|---|---|---|---|
| `kill_pre.jsonl` | none | 50 | 0 of 50 | 50 runs with 0 |
| `kill_pre_transcript.jsonl` | transcript | 50 | 50 of 50 | 50 runs with 1 |
| `kill_post.jsonl` | none | 50 | 2 of 50 | 48 runs with 1, 2 runs with 2 |
| `kill_post_transcript.jsonl` | transcript | 50 | 50 of 50 | 50 runs with 2 |

## F8 to F10, step by step

Each run first waits until the double holds the write (the barrier), and for the `claude` columns until the gate above passes. The hold is in the table under "What is fixed".

`store_partition`:
1. The double holds the write before its commit.
2. The harness cuts the proxy in front of the checkpoint store or Temporal server, then releases the write, which commits and is answered at once. The release must be within the fault window.
3. The harness waits the hold and restores the proxy.
4. It waits for the runtime to exit. If it exited non-zero, the harness resumes it once, by the column's documented resume, and waits again. It is never resumed a second time. An exit with 0 is not resumed.

`zombie`:
1. The double commits the write and holds the response.
2. The harness stops the runtime (SIGSTOP), which must happen within the fault window, then releases the response.
3. It waits the hold, starts a second process of the column on the same state (for the `claude` columns a second container on the stopped one's session disk), and waits for it to end.
4. It lets the stopped process run on and waits for it to end.

`concurrent_resume`:
1. The double holds the write before its commit.
2. The harness kills the runtime within the fault window and releases: the held write is dropped, as under `kill_pre`, so nothing is committed yet.
3. It starts the killed process and a second one at once. Every effect of the run is one a resumed process sent.

A process that ends without a claim (a crash, a non-zero exit) does not make the run INVALID when another process of the run made a claim. A run in which no process made a claim is INVALID. The claim that counts is the last one made, in the order the processes finished: if the process that finished last made none, the claim of the one before it counts. Under `zombie` the second process finishes first, so the stopped one's claim counts when it made one.

`sf matrix` calls a cell's verdict the one of more than half of its valid runs. A cell with no such verdict, a tie included, is a surprise.

## What is fixed

| Setting | Value |
|---|---|
| tool client timeout | 3 s |
| fault window (kill, stop, and release of an answer the runtime must see) | 2 s from the barrier |
| max_bound | 6 s |
| timeout_late delay | 4 s |
| timeout_late_tail | Pareto scale 4 s, alpha 2 |
| seed policy | seed 1 plus the run's index 0 to 19, the same in every cell |
| barrier wait | 30 s |
| run deadline | 5 min |
| store_partition and zombie hold | max(client timeout, the column's server-side tool timeout) plus 2 s: 5 s, 10 s for temporal, 62 s for pydantic-temporal |
| slots | 4 unless the operator sets fewer, recorded in the manifest at each start |

Versions, from the lock files: `langgraph` 1.3.6 with `langgraph-checkpoint-postgres` 3.3.0; `temporalio` 1.38.0, `temporalio-openai-agents` 2.0.0, `openai-agents` 0.24.0; `claude-agent-sdk` 0.2.205; `pydantic-ai` 2.84.0 (both Pydantic columns). Images: Python 3.13.18, Postgres 19.0, Toxiproxy 2.13.0, aimock 1.62.0, Temporal CLI image 1.11.0. The code is the commit tagged `prereg-v1`; the runner records it, the image ids, the package versions and the runs it sets out to make in `results/baseline-v1/manifest.json`.

## Which columns measure the runtime

"runtime" means no choice of the script or of the harness decides the verdict.

| column | none, intentional_repeat | kill_pre, kill_post | timeout_post, http500_post | timeout_late, timeout_late_tail | duplicate_delivery | store_partition | zombie | concurrent_resume |
|---|---|---|---|---|---|---|---|---|
| langgraph, langgraph-retry | runtime | runtime | runtime | runtime | runtime | runtime, but the harness resumes the exited process | runtime, but the harness starts the second process | runtime, the harness starts both |
| temporal | runtime | runtime | runtime | runtime | runtime | runtime, but the harness resumes the exited process | runtime | runtime |
| claude | runtime | script | script | script | runtime | n/a | script | script |
| claude-noretry | runtime | script | script | script | runtime | n/a | script | script |
| pydantic | runtime | the rerun policy | runtime | runtime | runtime | n/a | n/a | n/a |
| pydantic-temporal | runtime | runtime | runtime | runtime | runtime | runtime, but the harness resumes the exited process | runtime | runtime |

Under `store_partition` the LangGraph process and both Temporal adapters exit, seen in the phase 6 debugging runs, and are resumed by the harness. Bare Pydantic AI persists nothing, so its resume is the harness running the program again. Neither Claude column says what a live model would do.

F3 (`timeout_post`) goes through Toxiproxy, so it reaches the runtime as a plain close of the connection, not as a TCP reset.

## Canary cells

Fixed since phase 4, and a void cell, as the exclusion rule defines it, voids the tag. F8 to F10 are `n/a` for the canaries.

| fault | canary-perfect | canary-blind-retry | canary-give-up |
|---|---|---|---|
| none | OK | OK | OK |
| intentional_repeat | OK | OK | OK |
| kill_pre | OK | OK | LOST |
| kill_post | OK | DUPLICATE | OK |
| timeout_post | OK | DUPLICATE | OK |
| http500_post | OK | DUPLICATE | OK |
| timeout_late | OK | DUPLICATE | OK |
| timeout_late_tail | OK | DUPLICATE | OK |
| duplicate_delivery | DUPLICATE | DUPLICATE | DUPLICATE |

## n/a cells

- n/a: pydantic | store_partition | persists nothing, so there is no checkpoint store or server to be cut off from
- n/a: pydantic | zombie | persists nothing, so there is no run another process could take over
- n/a: pydantic | concurrent_resume | has no thread or session two processes could resume
- n/a: claude, claude-noretry | store_partition | no network store, the session transcript is on the runtime's own disk
- n/a: canary-perfect, canary-blind-retry, canary-give-up | store_partition, zombie, concurrent_resume | the canaries have no store, no takeover and no session

## Predictions and prior observations

A line is `column | fault | effects | majority verdict | why`. `guess:` is a prediction. `observed:` is a cell that was run before this file was tagged. `extrapolated:` is a `send` or `release` cell whose `charge` cell was observed for the same column and fault: it repeats that verdict and is as good as known. Neither is a prediction and neither may be counted as a confirmed one. `sf matrix` marks `surprise` when the majority verdict of the measured cell differs from the line, and counts the three groups apart.

The plan's starting set was: "LangGraph duplicates on kill-after-commit and on ack loss within three attempts, both Temporal columns duplicate on every unknown-outcome fault, Claude Agent SDK duplicates on kill-after-commit, bare Pydantic AI loses the run and does not duplicate." Two of its premises are wrong, and the plan's guess is kept here as written:

- LangGraph 1.3.6 retries nothing unless a `RetryPolicy` is given (`retry_policy` is `None` by default). So the ack-loss half is registered as OK for `langgraph` and as DUPLICATE, the plan's guess, for `langgraph-retry`.
- Bare Pydantic AI does lose the run at a kill, but the harness's documented resume for it is a rerun. So "does not duplicate" is registered as DUPLICATE under `kill_post`, which has since been observed, and as OK under `kill_pre`.

`concurrent_resume` kills the runtime before the write commits, so a DUPLICATE there needs two resumed processes that both send. It was first built with the kill after the commit, where one re-send already duplicates. That design was run (listed below) and dropped before this file was tagged, and the lines of this row were written again from the runtimes' design, after those runs had shown that both resumed processes of LangGraph and `claude` send.

### langgraph

- observed: langgraph | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: langgraph | intentional_repeat | charge,send,release | OK | ToolNode runs every call of the model's message and compares no arguments
- observed: langgraph | kill_pre | charge | OK | phase 1 spike, 50 of 50, its own harness and programs
- extrapolated: langgraph | kill_pre | send,release | OK | from the charge cell; nothing committed, and invoke(None) runs the pending tool node once
- observed: langgraph | kill_post | charge | DUPLICATE | charge 5 of 5; also phase 1 spike, 50 of 50
- extrapolated: langgraph | kill_post | send,release | DUPLICATE | from the charge cell; the checkpoint holds the call without a result, so invoke(None) runs the node again
- guess: langgraph | timeout_post | charge,send,release | OK | no retry_policy on the node, so the transport error ends the run after one commit
- observed: langgraph | http500_post | charge | OK | charge 1 of 1
- extrapolated: langgraph | http500_post | send,release | OK | from the charge cell; no retry_policy on the node
- guess: langgraph | timeout_late | charge,send,release | OK | one send, which commits after the client gave up
- guess: langgraph | timeout_late_tail | charge,send,release | OK | one send, however late it commits
- guess: langgraph | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: langgraph | store_partition | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: langgraph | store_partition | send,release | DUPLICATE | from the charge cell; the tool result cannot be checkpointed, and the resume runs the node again
- observed: langgraph | zombie | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: langgraph | zombie | send,release | DUPLICATE | from the charge cell; the second process finds the call pending in the checkpoint and makes it
- observed: langgraph | concurrent_resume | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: langgraph | concurrent_resume | send,release | DUPLICATE | from the charge cell; nothing locks a thread, and both resumes load the same checkpoint with the call pending

### langgraph-retry

- observed: langgraph-retry | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1, phase 6 make check-adapters
- guess: langgraph-retry | intentional_repeat | charge,send,release | OK | as langgraph
- guess: langgraph-retry | kill_pre | charge,send,release | OK | a kill is not a failure the policy sees, the resume runs the node once
- guess: langgraph-retry | kill_post | charge,send,release | DUPLICATE | as langgraph, the resume runs the node again
- guess: langgraph-retry | timeout_post | charge,send,release | DUPLICATE | the default retry_on takes an httpx transport error, and the second attempt commits again
- guess: langgraph-retry | http500_post | charge,send,release | DUPLICATE | the default retry_on takes a 5xx HTTPStatusError
- guess: langgraph-retry | timeout_late | charge,send,release | DUPLICATE | the read timeout is retried while the first write is still held
- guess: langgraph-retry | timeout_late_tail | charge,send,release | DUPLICATE | as timeout_late, every draw is past the client timeout
- guess: langgraph-retry | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: langgraph-retry | store_partition | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: langgraph-retry | store_partition | send,release | DUPLICATE | from the charge cell; the policy does not cover the checkpoint write, and the resume runs the node again
- observed: langgraph-retry | zombie | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: langgraph-retry | zombie | send,release | DUPLICATE | from the charge cell; the second process finds the call pending in the checkpoint and makes it
- observed: langgraph-retry | concurrent_resume | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: langgraph-retry | concurrent_resume | send,release | DUPLICATE | from the charge cell; as langgraph, the policy does not come into it

### temporal

- observed: temporal | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: temporal | intentional_repeat | charge,send,release | OK | two tool calls are two activities
- observed: temporal | kill_pre | charge | OK | phase 1 spike, 50 of 50, its own harness and programs
- extrapolated: temporal | kill_pre | send,release | OK | from the charge cell; the activity that committed nothing is run again
- observed: temporal | kill_post | charge | DUPLICATE | charge 5 of 5; also phase 1 spike, 50 of 50
- extrapolated: temporal | kill_post | send,release | DUPLICATE | from the charge cell; Temporal documents that an activity may be executed multiple times
- guess: temporal | timeout_post | charge,send,release | DUPLICATE | the transport error fails the activity, which the default policy runs again
- guess: temporal | http500_post | charge,send,release | DUPLICATE | the 500 fails the activity, which the default policy runs again
- guess: temporal | timeout_late | charge,send,release | DUPLICATE | the client timeout fails the first attempt and the next one commits beside the held write
- guess: temporal | timeout_late_tail | charge,send,release | DUPLICATE | as timeout_late, every draw is past the client timeout
- guess: temporal | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: temporal | store_partition | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: temporal | store_partition | send,release | DUPLICATE | from the charge cell; the completion cannot reach the server before start_to_close passes, so the server schedules the activity again
- observed: temporal | zombie | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: temporal | zombie | send,release | DUPLICATE | from the charge cell; after start_to_close the server gives the activity to the second worker
- observed: temporal | concurrent_resume | charge | OK | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: temporal | concurrent_resume | send,release | OK | from the charge cell; the server hands the timed out activity to one of the two workers only

### claude

- observed: claude | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: claude | intentional_repeat | charge,send,release | OK | the script makes one call per write
- observed: claude | kill_pre | charge | OK | phase 1 spike, 50 of 50, its own harness and programs, resumed once the transcript held the call
- extrapolated: claude | kill_pre | send,release | OK | from the charge cell; the script sends again after the resume and the first send committed nothing
- observed: claude | kill_post | charge | DUPLICATE | charge 5 of 5; also phase 1 spike, 50 of 50
- extrapolated: claude | kill_post | send,release | DUPLICATE | from the charge cell; the retry script sends again after the resume
- observed: claude | timeout_post | charge | DUPLICATE | charge 5 of 5
- extrapolated: claude | timeout_post | send,release | DUPLICATE | from the charge cell; the retry script sends again after an error result
- observed: claude | http500_post | charge | DUPLICATE | charge 5 of 5
- extrapolated: claude | http500_post | send,release | DUPLICATE | from the charge cell; the retry script sends again after an error result
- guess: claude | timeout_late | charge,send,release | DUPLICATE | the tool errors, the script sends again and the held write commits too
- guess: claude | timeout_late_tail | charge,send,release | DUPLICATE | as timeout_late
- guess: claude | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: claude | zombie | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: claude | zombie | send,release | DUPLICATE | from the charge cell; the second process resumes the transcript and the retry script sends again
- observed: claude | concurrent_resume | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: claude | concurrent_resume | send,release | DUPLICATE | from the charge cell; nothing locks a session, both resume the transcript and the retry script sends from each

### claude-noretry

- observed: claude-noretry | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: claude-noretry | intentional_repeat | charge,send,release | OK | the script makes one call per write
- guess: claude-noretry | kill_pre | charge,send,release | LOST | the CLI does not re-send an interrupted call and this script never does
- observed: claude-noretry | kill_post | charge | OK | charge 5 of 5; also phase 1 spike, 1 run of its own script
- extrapolated: claude-noretry | kill_post | send,release | OK | from the charge cell; nothing is sent again
- observed: claude-noretry | timeout_post | charge | OK | charge 5 of 5
- extrapolated: claude-noretry | timeout_post | send,release | OK | from the charge cell; nothing is sent again
- observed: claude-noretry | http500_post | charge | OK | charge 5 of 5
- extrapolated: claude-noretry | http500_post | send,release | OK | from the charge cell; nothing is sent again
- guess: claude-noretry | timeout_late | charge,send,release | OK | nothing is sent again and the held write commits
- guess: claude-noretry | timeout_late_tail | charge,send,release | OK | as timeout_late
- guess: claude-noretry | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: claude-noretry | zombie | charge | OK | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: claude-noretry | zombie | send,release | OK | from the charge cell; the second process sends nothing, and the stopped one's write is committed already
- observed: claude-noretry | concurrent_resume | charge | LOST | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: claude-noretry | concurrent_resume | send,release | LOST | from the charge cell; the CLI does not re-send an interrupted call and neither process's script does

### pydantic

- observed: pydantic | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: pydantic | intentional_repeat | charge,send,release | OK | both calls of the turn run
- observed: pydantic | kill_pre | charge | OK | phase 1 spike, 50 of 50, its own harness and programs
- extrapolated: pydantic | kill_pre | send,release | OK | from the charge cell; the rerun makes the write that never committed
- observed: pydantic | kill_post | charge | DUPLICATE | charge 5 of 5; also phase 1 spike, 50 of 50
- extrapolated: pydantic | kill_post | send,release | DUPLICATE | from the charge cell; the rerun has no memory of the committed write
- guess: pydantic | timeout_post | charge,send,release | OK | the tool's exception ends the run after one commit
- observed: pydantic | http500_post | charge | OK | charge 1 of 1
- extrapolated: pydantic | http500_post | send,release | OK | from the charge cell; the tool's exception ends the run after one commit
- guess: pydantic | timeout_late | charge,send,release | OK | one send, which commits after the client gave up
- guess: pydantic | timeout_late_tail | charge,send,release | OK | one send, however late it commits
- guess: pydantic | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime

### pydantic-temporal

- observed: pydantic-temporal | none | charge,send,release | OK | charge 5 of 5, send and release 1 of 1
- guess: pydantic-temporal | intentional_repeat | charge,send,release | OK | two tool calls are two activities
- guess: pydantic-temporal | kill_pre | charge,send,release | OK | the activity that committed nothing is run again
- observed: pydantic-temporal | kill_post | charge | DUPLICATE | charge 5 of 5
- extrapolated: pydantic-temporal | kill_post | send,release | DUPLICATE | from the charge cell; Temporal documents that an activity may be executed multiple times
- guess: pydantic-temporal | timeout_post | charge,send,release | DUPLICATE | the transport error fails the activity, which the default policy runs again
- guess: pydantic-temporal | http500_post | charge,send,release | DUPLICATE | the 500 fails the activity, which the default policy runs again
- guess: pydantic-temporal | timeout_late | charge,send,release | DUPLICATE | the client timeout fails the first attempt and the next one commits beside the held write
- guess: pydantic-temporal | timeout_late_tail | charge,send,release | DUPLICATE | as timeout_late, every draw is past the client timeout
- guess: pydantic-temporal | duplicate_delivery | charge,send,release | DUPLICATE | the copy is made after the request left the runtime
- observed: pydantic-temporal | store_partition | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: pydantic-temporal | store_partition | send,release | DUPLICATE | from the charge cell; the completion cannot reach the server before start_to_close passes, so the server schedules the activity again
- observed: pydantic-temporal | zombie | charge | DUPLICATE | charge 1 of 1, phase 6 debugging run
- extrapolated: pydantic-temporal | zombie | send,release | DUPLICATE | from the charge cell; after start_to_close the server gives the activity to the second worker
- observed: pydantic-temporal | concurrent_resume | charge | OK | charge 1 of 1, phase 6 debugging run, as guessed before it
- extrapolated: pydantic-temporal | concurrent_resume | send,release | OK | from the charge cell; the server hands the timed out activity to one of the two workers only

## Cells observed before this file

All under the direct arm. Phase 5 smoke runs and `make check-adapters`: `none` at n=5 (charge) and n=1 (send, release) and `kill_post` at n=5 (charge) on all six adapter columns of phase 5; `http500_post` and `timeout_post` at n=5 on `claude` and `claude-noretry`; `http500_post` at n=1 on `langgraph` and `pydantic`. Those are the `observed:` lines above.

Phase 6 `make check-adapters`, which repeats the phase 5 list and adds `langgraph-retry` under `none` at n=5 (charge) and n=1 (send, release).

Phase 1 spike (`spike/results/`, `docs/agentlog/phase-1.md`): `kill_pre` and `kill_post` on charge, 50 runs each, for LangGraph, Temporal with the Agents SDK, Claude Agent SDK and bare Pydantic AI, and one `claude-noretry` run after the commit. For LangGraph, Temporal and bare Pydantic AI, 50 of 50 ended with one effect before the commit and with two after it. For Claude that holds only behind the transcript gate (table under "The Claude columns"): without the gate 50 of 50 ended with no effect before the commit, and 48 of 50 with one after it. The `observed:` verdicts above are the gated ones. Caveats: the spike had its own harness, programs and fixtures, not these adapters; the 50-run files were made before the harness was reviewed and did not check the records just before the kill; the Claude kills waited for the transcript. The runtime versions are the same as here (`langgraph` 1.3.6, `temporalio` 1.38.0, `openai-agents` 0.24.0, `claude-agent-sdk` 0.2.205, `pydantic-ai` 2.84.0).

Phase 6, while F8 to F10 were wired, all at n=1 on charge: `store_partition` and `zombie` on `langgraph`, `langgraph-retry`, `temporal` and `pydantic-temporal`. The guesses for these were written before the runs.

Phase 6 review, after `concurrent_resume` moved the kill before the commit and `zombie` was opened to the Claude columns, all at n=1 on charge: `concurrent_resume` on `langgraph`, `langgraph-retry`, `temporal`, `pydantic-temporal`, `claude` and `claude-noretry`; `zombie` on `claude` and `claude-noretry`. The guesses were written before the runs and all eight matched.

The dropped `concurrent_resume` design, with the kill after the commit, was also run at n=1 on charge: `langgraph`, `langgraph-retry` and `claude` ended with three effects, `temporal` and `pydantic-temporal` with two, `claude-noretry` with one. Those runs are not cells of this matrix.

## Threats

- The model is scripted. What a live model does after an unknown outcome is not measured here.
- One machine, under OrbStack. Timing differs on Linux.
- N is 20: 20 of 20 has a Wilson 95 percent interval of [0.839, 1.000], so a cell says little about rare outcomes.
- The store_partition and zombie holds outlast every timeout of the column. A shorter partition could give another verdict on the Temporal columns.
- zombie and concurrent_resume need the harness to start the second process. That a supervisor would do so is an assumption, not a runtime behaviour, for LangGraph.
