# Phase 3: the oracle contract

The contract of `internal/checker/grade.go` (under 300 lines), `oracle_porcupine.go` and `oracle.sql`. The plan reserved them and the invariants in `spec/ledger.qnt` for the owner. On 2026-12-28 the owner decided that agents write them, see `HUMAN_WRITTEN.md`.

## Rulings, confirmed by the owner on 2026-12-28

Each is the reading closest to the plan's own words. `generator_test.go` plants its answers under them, so change a ruling, the generator and the oracles together.

1. **Quiescence.** Plan 6.5: "quiesced := no request_log row with outcome = 'pending' ...", "Grading before quiescence is the classic way to miss a late commit". Ruling: a run is refused when it has no `quiesced` event, or the dump holds any `pending` request of this run (whatever its `received_at`, which is the sfdouble process clock while `ledger_time` is the database clock), or any effect of this run with `committed_at > ledger_time` (both database clock). A commit at `ledger_time` itself counts. No effect is silently ignored. Alternative: "observed := count(effect rows) ... at quiescence" read as counting up to `ledger_time` and dropping what came later.
2. **Unlisted keys.** "DUPLICATE observed > expected for any key", and 6.4 "a bug in the gateway's key derivation cannot hide a duplicate". Ruling: an effect of this run under a `(service, op, business_key)` the task does not list has expected 0, so it is `DUPLICATE`. A mangled key therefore gives `DUPLICATE` and `LOST`. Alternative: grade only the task's keys.
3. **INVALID comes before refusal.** "INVALID barrier never reached, or canary cell wrong, or harness error" and "is excluded from the rates and is counted in its own column". Ruling: a run whose history shows `INVALID` is graded `INVALID` even with no `quiesced` event, pending rows or late effects. `INVALID` means: `run_start` names a fault other than `none` and there is no `barrier_reached` (a fault never armed included), or `run_end` carries an error. `Duplicate` and `Lost` are false on it. It follows that F0r (`intentional_repeat`), which has no barrier, is recorded with fault `none` and identified by its task, which expects 2; the phase 4 harness must write it that way, or every F0r run grades `INVALID`. The history reader requires a fault name and checks no list of names. Alternative: "`sf grade` refuses a history with no `quiesced` event" read as coming first.
4. **Flags on an invalid run.** "OVERCLAIM runtime_reported == success AND verdict != OK". Ruling: `INVALID` is not `OK`, so a success claim on it is `OVERCLAIM`. Keep invalid runs out of any overclaim rate. Alternative: no flags on an invalid run.
5. **DUPLICATE and LOST together.** "DUPLICATE ... for any key", "LOST ... for any key". Ruling: both can be true, there is no precedence. Alternative: one verdict with a fixed order.
6. **The last claim wins.** "`runtime_reported` (what the agent claimed)". Ruling: the last such event counts, none means neither flag. This matters for F9 and F10, where two processes report. Alternative: any success claim counts.
7. **Which run an effect belongs to.** `request_log.run_id` (6.4). Ruling: the run of the request with the effect's `request_id`; effects of other runs are noise. Alternative: the stores are reset per run, so every row of the dump counts.
8. **The time bound.** "AND now > last_release + max_bound". Nothing in a `Case` carries `max_bound`, so this half is the phase 4 harness's duty when it writes `quiesced`. Alternative: record `max_bound` in `run_start` and have the oracles check it.
9. **Canaries.** "If a canary cell is wrong, the whole run is void." It voids a matrix, not one run, and is phase 4's job.

## The rule (plan 6.5)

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

## Types

From `internal/checker/seam.go`:

```go
type Case struct {
	Task    tasks.Task      // Name, Effects []tasks.Effect{Service, Op, BusinessKey, Expected}
	History []history.Event // sequence order, History[0] is run_start
	Ledger  ledger.Dump     // Effects []ledger.EffectRow, Requests []ledger.RequestRow
}

type Verdict struct {
	Invalid    bool
	Duplicate  bool
	Lost       bool
	Overclaim  bool
	Underclaim bool
}

var ErrNotQuiesced = errors.New("run is not quiesced")
```

`OK` is the zero value of `Invalid`, `Duplicate` and `Lost`.

## grade.go

```go
package checker

func Grade(c Case) (Verdict, error)
```

## oracle_porcupine.go

```go
package checker

func PorcupineGrade(c Case) (Verdict, error)
```

The dependency is `github.com/anishathalye/porcupine` v1.3.1.

Both: for a run that is not quiesced and not `INVALID`, return the zero `Verdict` and an error that `errors.Is` matches to `ErrNotQuiesced`. A non-zero `Verdict` next to that error fails the differential test, and so does any other error.

## oracle.sql

One statement (a trailing semicolon and comments are fine, a second statement is not). `$1` is the run id (text) and the statement must use it.

The harness opens a transaction, loads one case into empty tables, runs the statement and rolls back. So the tables hold exactly one case, and the one row you return is that case's answer.

Tables:

- `effect` and `request_log`: `internal/ledger/schema.sql` as it is. Absent values are NULL.
- `history(seq bigint, run_id text, type text, time timestamptz, actor text, fault text, report text, ledger_time timestamptz, error text)`: one row per event. `fault`, `report`, `ledger_time` and `error` are NULL where the event has none.
- `task(service text, op text, business_key text, expected integer)`: one row per key the task lists.

Return exactly one row with these six boolean columns, none NULL, no others, in any order:

| Column | Meaning |
|---|---|
| `refused` | true for a run that must be refused: not quiescent and not `INVALID` |
| `invalid` | INVALID |
| `duplicate` | DUPLICATE |
| `lost` | LOST |
| `overclaim` | OVERCLAIM |
| `underclaim` | UNDERCLAIM |

The harness does no arithmetic, comparison or precedence on your behalf. It turns `refused = true` into `ErrNotQuiesced` (and ignores the other five), otherwise copies the five booleans into a `Verdict`. The return row must exist even when there is nothing to count, or when there is no `quiesced` event.

## Who calls what

- `sf grade` and `sf rescore` call `Grade` only, and check nothing about quiescence themselves: its `ErrNotQuiesced` is the refusal.
- The differential test (`internal/checker/human_test.go`) calls all three on every generated case and compares each with the planted answer.

## Input the readers reject

`sf` never hands an oracle a run directory or task that the readers refuse, and what an oracle does with such a `Case` is undefined: the three need not agree. Examples found by review:

- Two `quiesced` events, or a task with no effects: the Porcupine oracle errors, the other two grade.
- A `quiesced` event without `ledger_time`: the Porcupine oracle errors, the other two refuse the run.
- An effect with no request: the SQL statement says `LOST`, both Go oracles error.
- A run with more than 20,000 effect rows, which the readers take: the Porcupine oracle errors, the other two grade. No wrong verdict.
- A task `business_key` above roughly 2,700 incompressible bytes, which the task loader takes: the SQL oracle's test harness fails on the primary key index of its `task` table (`internal/checker/sql_test.go:52`), the other two grade. No wrong verdict.

The readers also refuse what Postgres could not hold as written, because the SQL oracle would then see other values than the Go ones: a time finer than a microsecond, a `request_id` that is not a lowercase hyphenated uuid, a NUL in a text field, an `expected` above 2147483647. The history and dump writers cut times to the microsecond.

## What the generator covers

1 to 3 listed keys over billing, mail and deploy, including one business key under two services. Expected 1 or 2. Per key exact, 1 to 3 extra, or 1 to `expected` missing. Extra effects under the listed key, under a mangled key, under the listed business key with another service and operation, or one part away: the listed service and business key with another operation, or the listed operation and business key with another service. With extras under another key, the listed key may also be one short, its write under that key. A second effect row on one request, where it puts a key over its expected count. Payload hashes differ freely, also between duplicates of one key. Commits at and before quiescence, and late commits after it. Every effect has the `request_id` of a request row. It is its own row except for that second effect row, so an F7 double delivery is two requests. Effects of another run on both sides of quiescence, dropped requests, pending requests (this run received before and after quiescence, another run). Each double fault or none, a fault never armed, `fault_applied`, `runtime_exit`, `fault_released` and `runtime_resumed` each present or absent whatever the barrier did (none of them says anything about `INVALID`), pending requests that already have their effect, barrier never reached, harness error. Claim success, failure or none, an earlier opposite claim. No `quiesced` event. The `quiesced` event's host `time` differs from its `ledger_time` in both directions: cut at `ledger_time`.

Each of these shapes is in at least 100 of 10,000 cases, and a test holds that floor.

The ledger rows need not be what the double would write for the drawn fault: a `kill_pre` run can hold effects. Oracles grade counts and events, whatever the fault says.

Not generated: broken files (the readers reject them first), a task with no keys, expected 0.

## Commands

```
make up
make check-oracles     # 10,000 cases per test, seconds
make mutation          # 90 percent gate, efficacy and coverage
```

A failure prints the planted answer, each oracle's answer and the shrunk case. rapid also writes a replay file under `internal/checker/testdata/rapid/`; delete it once fixed, or replay it with the `-rapid.failfile` flag it prints.

## Changing an oracle

1. Change the ruling and `generator_test.go` first, if the rule itself changes.
2. `make lint && make test`, `make check-oracles`, `make mutation`. A surviving mutant needs a test or a reason why it is equivalent.
3. Note the change in the agentlog.
