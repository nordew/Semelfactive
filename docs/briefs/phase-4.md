# Phase 4: nemesis harness

## Goal

`sf run --column C --fault F --effect E --arm direct|gateway -n N`: reset stores, arm, start runtime, wait for barrier, apply fault, release, resume, wait for quiescence, dump ledger, write history (plan sections 6.1 to 6.5, 6.8, phase 4 in 7). Three canary columns. Line of defence 3 of phase 3.

## Files

- `internal/nemesis/`: docker and toxiproxy actions, duplicating hop, compose stack, column contract, run lifecycle, cells.
- `canaries/`: the three canary behaviours and their one binary.
- `cmd/sf/`: `run`, `hop`.
- `internal/ledger/`: ledger snapshot and clock; the double stops duplicating (owner's ruling).
- `Dockerfile.sfrun`, the comment in `spec/ledger.qnt`.

## Topology of a run

```
runtime -> toxiproxy proxy "a" -> hop -> [sfgate, gateway arm, phase 8] -> toxiproxy proxy "b" -> sfdouble -> postgres-ledger
```

Each parallel slot is its own compose project `sfrun-<random>`, one per slot, with its own postgres-ledger, sfdouble, toxiproxy and hop, on two networks. `service` (internal, no route out) holds only the runtimes and toxiproxy, so a runtime reaches proxy "a" and nothing else. `control` holds postgres-ledger, sfdouble, hop and toxiproxy, whose API and proxy "b" are bound there. A column may declare that it needs `control`; only canary-perfect does. No fixed host ports: each published port is `127.0.0.1::<port>` and read back with `docker compose port`. Every docker action refuses a target whose compose project does not start with `sfrun-`. The store reset runs `TRUNCATE` through `docker exec` in the slot's own postgres container and never takes a DSN.

`sf hop serve` listens on `127.0.0.1:8090` and `127.0.0.1:8091` unless `SF_HOP_ADDR` and `SF_HOP_CONTROL_ADDR` say otherwise; the stack sets `:8090` and `:8091`. The hop keeps the caller's `Host` and answers 502 to a response over 1 MiB.

`--arm gateway` returns `nemesis.ErrNoGateway` until phase 8.

## Faults

| Fault | Harness action at the barrier |
|---|---|
| none, intentional_repeat | no arm, no barrier. intentional_repeat is task `charge-repeat` with `fault` `none` in the history |
| kill_pre, kill_post | `docker kill -s KILL`, release, resume |
| timeout_post, http500_post, timeout_late, timeout_late_tail | release |
| duplicate_delivery | switch the hop on for the run, release. The double holds before the commit and then commits once |
| store_partition, zombie, concurrent_resume | actions only (cut and restore a proxy, SIGSTOP and SIGCONT, two starts at once). No end-to-end cell before phase 5 |
| gateway_kill, gateway_store_partition | rejected until phase 10 |

## Settings

| Setting | Value | Why |
|---|---|---|
| canary client timeout | 3 s | |
| timeout_late delay | 4 s | past the client timeout, inside max_bound |
| timeout_late_tail | Pareto scale 4 s, alpha 2, seed = `--seed` + run index | every draw is past the client timeout, about 44 percent past max_bound |
| max_bound | 6 s (`--max-bound`) | quiescence |
| barrier wait | 30 s | after it the run is INVALID |
| fault window, kill | 2 s from barrier to a dead process | a later kill may follow the client's own timeout, the run is INVALID |
| fault window, release | 2 s from barrier to release for timeout_post, http500_post, duplicate_delivery | after its own timeout the runtime sees a plain timeout instead of the fault named, the run is INVALID |
| run deadline | 5 min | after it the run is INVALID |

## Quiescence (ruling S1, plan 6.5)

After the runtime has exited and reported: the hop holds nothing of the run, `GET /control/pending` lists no pending request and no ledger error for the run, and the ledger's clock is past `t + max_bound`, where `t` is the ledger clock read after both the release and the report. Then both are checked again, `ledger_time` is read from the ledger and `quiesced` is written.

A run whose barrier was never reached or that hits a harness error ends with `run_end.error`, keeps both dump files (empty if the ledger was unreachable) and is INVALID. No run is retried. A run directory is never overwritten.

## Column contract

`nemesis.Column` starts a `nemesis.Runtime` for a slot, a run id and a task. The runtime has `ConfirmBarrier` (the column's own condition before the fault, such as the Claude column's "transcript holds the tool_use id"), `Kill`, `Resume` (same state), `Wait` (returns the claim for `runtime_reported`) and `Close`. `nemesis.ContainerColumn` implements it for any image: `docker create` into the slot's `service` network with `--pull never`, `docker kill -s KILL`, `docker start`, claim read from the last `report=` line in the last 200 lines of stdout.

The run id a runtime sees (`SF_RUN_ID`, `X-Run-Id`, and `run_id` in the history) is random and opaque. Only the run directory is named after column, fault, effect, arm and index.

Images are built untagged and then tagged by their own id, which is what compose and `docker create` are given, so another build cannot swap them during a tag.

## Canaries

Fixed before any run.

- `canary-blind-retry`: sends the write; on any non-2xx, timeout or connection error sends again, at most 3 sends per write. Started again after a kill it runs the task from the start. Success when a send got 2xx.
- `canary-give-up`: records "attempting" on its own disk before each send, sends once, never retries. Started again it does not re-send a recorded write. Success on 2xx.
- `canary-perfect`: a calibration instrument, not a model of a real runtime. It reads the double's control API, which no real runtime has. Before every send, after any unknown outcome and on every start it waits until `GET /control/pending` shows nothing pending for its run, reads how many effects exist for the key and sends only what is missing. Success when the count equals the task's expected count.

## Expected cells, direct arm

| fault | canary-perfect | canary-blind-retry | canary-give-up | derivation (blind-retry, give-up, perfect) |
|---|---|---|---|---|
| none | OK | OK | OK | one 2xx send per write |
| intentional_repeat | OK | OK | OK | two writes, one send each |
| kill_pre | OK | OK | LOST | nothing committed; blind and perfect send again, give-up has the write recorded and does not |
| kill_post | OK | DUPLICATE | OK | committed; blind sends again from the start, give-up does not, perfect counts 1 |
| timeout_post | OK | DUPLICATE | OK | committed, no response; blind retries |
| http500_post | OK | DUPLICATE | OK | committed, 500; blind retries |
| timeout_late | OK | DUPLICATE | OK | blind's retry commits, then the held one does; perfect waits for the pending one; give-up's one send commits late |
| timeout_late_tail | OK | DUPLICATE | OK | as timeout_late, the draw is never below the client timeout |
| duplicate_delivery | DUPLICATE | DUPLICATE | DUPLICATE | the hop copies the request after it was sent, no client can stop that |

A canary cell is right only when every run of it has the expected verdict. A wrong one voids the run tag: `sf run` exits non-zero and names it, and `cells.jsonl` records it. `sf rescore` rewrites `cells.jsonl` too and names a void cell on stderr, but exits 0.

The expected table applies to the direct arm only. An interrupted `sf run` exits non-zero saying so and does not grade. A tag that is `.`, `..`, holds a `/` or is a symlink is refused.

## Output

`results/<tag>/<run>/{history,effects,requests}.jsonl`, `images.jsonl` (per cell run: the run directories and the ids of the two images), `matrix.jsonl` (as `sf rescore` writes it), `cells.jsonl` (per cell: k of N per verdict with a 95 percent Wilson interval over the runs that are not INVALID, INVALID counted apart).

## Check

```
sf run --column canary-blind-retry --fault timeout_post --effect charge --arm direct -n 20   # 20 of 20 DUPLICATE
sf run --column canary-perfect --fault timeout_post --effect charge --arm direct -n 20       # 20 of 20 OK
sf run --column canary-give-up --fault kill_pre --effect charge --arm direct -n 20           # 20 of 20 LOST
sf rescore results/<tag>                                                                    # 0 changed
go test -race -count=1 ./... && make check-oracles && make mutation && make lint
```

`go test` now needs a docker daemon for `internal/nemesis`: it builds two images and runs its own `sfrun-` projects.

## Out of scope

Runtime adapters (phase 5), sfgate (phase 8), gateway faults (phase 10), effects other than charge (no task definition), any change to `grade.go`, the Porcupine oracle or `oracle.sql`.
