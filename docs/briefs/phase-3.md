# Phase 3: checker and its verification

## Goal

`sf grade` and `sf rescore`, and lines of defence 1, 2, 4 and 5 around a three-oracle checker (plan sections 6.5, 7 phase 3, 9.2). Line 3, the canaries, lands in phase 4.

## Trust boundary

`internal/checker/grade.go`, `oracle_porcupine.go`, `oracle.sql` and the invariants in `spec/ledger.qnt` are agent-written by the owner's decision of 2026-12-28, listed in `HUMAN_WRITTEN.md`. A change to them needs the three-oracle check and the mutation gate green and a note in the agentlog. The oracle contract and its rulings are in `docs/briefs/phase-3-human.md`.

## Files

- `internal/history/`: events of plan 6.5, JSONL reader and writer.
- `internal/ledger/dump.go`: `effects.jsonl` and `requests.jsonl`.
- `tasks/`: task type, loader and definitions.
- `internal/checker/seam.go`: oracle types. Tests beside it: generator, differential harness, SQL leg.
- `cmd/sf/`: `grade`, `rescore`.
- `spec/ledger.qnt`.
- `Makefile` (`check-oracles`, `mutation`, `spec`), CI job `mutation`.

## Formats

A run directory is one directory under `results/<run-tag>/`:

```
results/<run-tag>/
  matrix.jsonl              written by sf rescore
  <run>/history.jsonl
  <run>/effects.jsonl       rows of effect (plan 6.4)
  <run>/requests.jsonl      rows of request_log
```

The harness always writes both dump files, empty when the ledger was unreachable. A run whose `run_end` carries an error can then be graded `INVALID`; without the files it cannot be read, and `rescore` writes no matrix for the whole tag.

An F0r run (plan 6.3, `intentional_repeat`) injects nothing and has no barrier. The harness writes `fault` `none` in its `run_start` and no `fault_armed`; the run is identified by its task, which expects 2 (`charge-repeat`). Writing `intentional_repeat` there would grade it `INVALID`. Its `matrix.jsonl` line has `fault` `none`, so a report finds the F0r row by task.

An F7 run (`duplicate_delivery`) is injected by a duplicating hop in front of the gateway (owner's ruling of 2026-12-28). Its `run_start` names the fault, so its history still needs a `barrier_reached` event, or it grades `INVALID`.

History: one JSON object per line with `type`, `run_id`, `time`, `seq`, `actor`. `seq` starts at 1 and has no gaps. The first event is `run_start` with `task`, `task_hash` (`tasks.Task.Hash`) and `fault` (`none` for a control run), plus `column`, `effect`, `arm`. The last is `run_end`, with `error` for a harness error. `fault_armed` carries `fault` and `delay_ms`, `barrier_reached` `request_id`, `runtime_reported` `report` (`success` or `failure`), `quiesced` `ledger_time` (the ledger database's `clock_timestamp()`). A field on another event type is refused. `history.Writer` enforces the same, and its `Close` fails without `run_end`.

A dump is refused if an effect has no request, a committed request has no effect, or a dropped request has one.

Task definition, `tasks/<name>.json`: `{"name","effects":[{"service","op","business_key","expected"}]}`.

## CLI

```
sf grade [-tasks dir] <run-dir>
sf rescore [-tasks dir] <results/tag>
```

`-tasks` defaults to `tasks`. Output is one line per run, `<run_id> <verdict> [flags]`, where verdict is `OK`, `INVALID`, `DUPLICATE`, `LOST` or `DUPLICATE+LOST`. A refusal by the grader is a non-zero exit that names the run and prints no verdict. A run whose `task_hash` differs from the task file is refused with both hashes, so an edited task needs a new run or an explicit decision. `rescore` grades every run, lists all that were refused or failed and then writes nothing. Otherwise it prints `changed`, `added` and `removed` lines and a count. `matrix.jsonl` holds `run_id, task, column, fault, effect, arm, verdict, flags`, sorted by `run_id`. It is rewritten only when every run directory can be graded. The old one is read strictly (no unknown fields, empty or repeated run ids) and a symlinked matrix is refused. `rescore` also refuses a symlinked tag directory and a symlink inside one.

Times are no finer than a microsecond, `request_id` is a lowercase hyphenated uuid, no text field holds a NUL and `expected` fits an int32. The writers cut times to the microsecond.

Every file read from a run directory, the old matrix and the task file must be a regular file, not a symlink. A file is at most 16 MiB and a line 64 KiB (a task file 64 KiB). JSON keys must be spelled as written here and appear once. `run_id`, `task`, `task_hash`, `column`, `effect`, `arm` and `fault` hold no control characters.

## Check

```
make up
make test
make lint
make check-oracles
make mutation
make spec                    # needs node
```

## Out of scope

The nemesis harness, canaries, `sf run`, `sf matrix`, Wilson intervals, taking a dump from a live ledger.
