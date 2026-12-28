# Phase 3 log, agent half

The first paragraph below describes the first half. The last section records how the phase was closed.

The phase is not done: the three oracles and the invariants are not written. `make check-oracles` and `make mutation` fail to build until they are. CI has not run.

## Produced

`internal/history`, the ledger dump in `internal/ledger/dump.go`, `tasks/` with `charge-once` and `charge-repeat`, the oracle seam, the generator and differential harness with its SQL leg, `sf grade` and `sf rescore`, `make check-oracles`, `make mutation`, a CI `mutation` job. Contract and owner steps: `docs/briefs/phase-3-human.md`.

## Decisions

- The grading rulings are provisional and listed first in `docs/briefs/phase-3-human.md`. The review replaced three: a late commit or any pending request refuses the run, an unlisted key is a duplicate, and `INVALID` comes before refusal.
- The verdict is a set of booleans, so `DUPLICATE` and `LOST` need no precedence. The SQL column is `refused`, so the statement can say "grade it" for an invalid run that is not quiescent.
- `quiesced` carries the ledger database's clock, so a late commit is one with `committed_at` after it, free of host and container clock skew.
- `run_start` records `task_hash`. An old run is not rescored against an edited task, which also means a wrong expected count cannot be fixed by editing the task alone.
- The generator, harness and SQL loader are `_test.go` files. Mutation testing then touches only checker code, and no non-test code grades.
- The harness takes its case count from `-rapid.checks`, not from a parameter that would override the phase check.
- `oracle.sql` is read at run time, not embedded, so the compiler names the missing Go symbols.
- `make mutation` gates mutant coverage as well as efficacy at 90, or untested code would pass. It fixes `RAPID_SEED`.
- A guard test fails `make test` as soon as any hand-written file exists without the build tag.
- `make test` has `-count=1`. CI's gated job runs `make check-oracles` before `make mutation`.

## Review

Found by review, each reproduced by a failing test before the fix:

- A late commit was ignored or graded as quiescent. On the old generator 4,794 of 10,000 cases broke ruling 1, 400 ruling 2 and 571 ruling 3.
- The generator kept the event time equal to `ledger_time` and every payload hash equal, and its self-test did not tie `INVALID` or the claims to the built history.
- The history reader took incomplete histories, the dump reader torn dumps, `rescore` an edited task, a loose old matrix and a symlinked one.

Shapes in 10,000 generated cases (floor 100, held by a test):

| Cases | Shape |
|---:|---|
| 920 | barrier never reached |
| 3242 | barrier_reached without fault_applied |
| 3261 | barrier_reached without fault_released |
| 3274 | barrier_reached without runtime_exit |
| 3301 | barrier_reached without runtime_resumed |
| 3152 | claim failure |
| 3466 | claim success |
| 2198 | duplicate |
| 751 | duplicate and lost |
| 873 | duplicate only under an unlisted key |
| 5151 | expected two |
| 786 | fault never armed |
| 1709 | fault_applied without barrier_reached |
| 1703 | fault_released without barrier_reached |
| 1247 | harness error |
| 2734 | invalid |
| 437 | invalid with late commit |
| 472 | invalid with pending request |
| 335 | invalid without quiesced event |
| 2049 | lost |
| 3382 | no claim |
| 606 | ok |
| 5215 | one key, different payloads |
| 7277 | other run effect |
| 4767 | other run effect after quiescence |
| 1830 | other run pending |
| 2146 | overclaim |
| 944 | pending request with an effect |
| 4048 | quiesced event clock ahead of ledger_time |
| 4398 | quiesced event clock behind ledger_time |
| 2860 | refused |
| 1012 | refused: late commit |
| 856 | refused: no quiesced event |
| 718 | refused: pending, received after |
| 668 | refused: pending, received by quiescence |
| 1696 | runtime_exit without barrier_reached |
| 1698 | runtime_resumed without barrier_reached |
| 1694 | shared business key |
| 2559 | three keys |
| 1671 | two opposite reports |
| 304 | underclaim |

## Second review

- The four nemesis events came with `barrier_reached`, so a grader could key `INVALID` on any of them. Each is now drawn on its own.
- A pending request never had its effect, the shape of a held `kill_post`. Some now do.
- The self-test now compares the whole claim list, the late rows of other runs, dropped requests, request faults and the armed fault.
- F0r records fault `none` and is told apart by its task. The harness always writes both dump files.
- `history.Find` had no caller outside its test and is gone.

## Security scan of dae26d0

Nothing blocking, five fixes, each reproduced by a test first and each protection broken on purpose afterwards.

- Readers: `ledger.OpenRegular` (O_NOFOLLOW, O_NONBLOCK, regular files only) and `ledger.ReadCapped` (16 MiB a file, 64 KiB a line). The history `Writer` refuses what would pass a cap. The task loader had the same weakness and uses both. `WriteDump` does not check the caps: a dump over them is refused when read.
- Control characters are rejected in every history and matrix field that is printed or copied into the matrix, a superset of run_id, task and task_hash.
- `rescore` refuses a symlinked tag directory. A symlinked run directory, graded before, now fails the run of `rescore`: it reads from outside the tree, and skipping it would drop a run unnoticed. `sf grade <link>` still follows the directory a person names, but not links to files inside it.
- Repeated and misspelled JSON keys are refused by `ledger.DecodeStrict`.
- The CI mutation job has `timeout-minutes: 30`.

The shared code is in `internal/ledger` because `Dockerfile.sfdouble` copies only that package.

After these fixes `go test -race -count=1 ./...` passes (366 passed, 0 failed, 0 skipped), `internal/checker` passes with `-rapid.checks=10000` (70 passed), `make lint` reports 0 issues and actionlint is clean.

## Failed on the way

- A table and a column both named `expected` made `expected::text` mean the column. The loader test caught it; the table is `task`.
- A harness assertion expected the shrunk claim case to report `failure`; rapid shrinks to `success`.
- A generator that planted `DUPLICATE` without adding the rows stayed green under a deliberate break. The test now ties planted flags to planted counts.
- `rescore` skipped a symlinked run directory. Reproduced by a test, then fixed.
- A first cut of the new first-event rule reported a wrong first line as a sequence error. An existing case caught it.
- The shrunk counterexample sometimes kept three keys, about 30 failures in 300 runs, while single runs passed. Keys drawn in a loop could not be deleted by shrinking; they are now a `rapid.SliceOfN`.
- A second flake, 8 in 300: a claim assertion demanded one of two valid local minima. It now asserts only that the report shows the claim.
- Most CLI code was written together with its tests, so it never showed a failing run first. Each test was broken on purpose afterwards.

## Checks

After the review fixes: `go test -race -count=1 ./...` passes (300 passed, 0 failed, 0 skipped), `internal/checker` passes with `-rapid.checks=10000` (70 passed), `make lint` reports 0 issues and actionlint v1.7.12 is clean. The harness tests are stable over 500 repeats. On `internal/history`, `make mutation` scores 100 percent efficacy and 98.08 coverage. Before the review a threshold of 100 exited 11 and, with tests removed, a threshold of 95 exited 10. `go vet -tags humanchecker ./...` fails on the missing `Grade` and `PorcupineGrade` only.

## Not verified

- The mutation run on `internal/checker` itself, and its duration.
- Analyzers on the tagged files: they stop at the type errors.
- The CI `mutation` job on a runner.

## Closing the phase, 2026-12-28

The owner decided that agents write the four reserved files, and confirmed the rulings. The plan's answer to objection 9.2 ("the builder types the grading code by hand") no longer holds and the write-up must say so.

- Three agents wrote one oracle each, without reading each other's code or the generator. All three gave the planted answer on 10,000 cases.
- Removed the `humanchecker` build tag, the stub grader, its test and the guard test. `make test` now runs the differential test, `sf` grades with `grade.go`, and the CI `mutation` job always runs.
- Added five fixture runs in `cmd/sf/testdata/tag` with verdicts derived from plan 6.5 before the first run. All matched.
- Mutation on `internal/checker`: 91.14 percent (72 of 79) before new tests, 97.47 percent (77 of 79) after `malformed_test.go`, coverage 100. The two survivors are equivalent: `10 * time.Second` to `10 / time.Second` makes `porcTimeout` 0, which Porcupine reads as no limit, and every history here terminates; `expected[k] += 0` to `-= 0` is the same value.
- `grade.go` accepts a task that lists a key twice or expects 0, and a history without run_id or fault. `oracle_porcupine.go` refuses them. The readers and the task loader are what keep such input out of `grade.go`.
- `spec/ledger.qnt`: seven invariants, each shown failing under a matching break of the model. `make spec` is random simulation (1,000,000 traces of 30 steps, about 35 s), not a proof. `quint verify` needs Java, which was not installed, so it was not run. `spec` is not in CI: it has not been tried on a runner and fetches from npm and GitHub on first use.

### Failed on the way

- A backup of `cmd/sf/grade.go` overwrote the backup of `internal/checker/grade.go`, which was untracked, and the restore wrote the wrong file over it. It was rewritten from its earlier printout in the same session and matches the original sha1 `c4f6a6a936f4465fdaf444f686849daa902b5389`.
- The first `refused` fixture held a committed effect, so it stayed refused with the `quiesced` check removed. It now has no effect.

### Open for phase 4

The `duplicate_delivery` fault plan of the double is still there. With F7 injected by a hop, the harness must decide who writes `barrier_reached`.

## Review of the closing work, 2026-12-28

No oracle gave a wrong verdict on input it was meant for. Fixed:

- The readers took values Postgres cannot hold as written, and the SQL oracle then disagreed with the Go ones: a commit 400 ns after `ledger_time` (SQL said OK, the others refused), a `request_id` that is no uuid or differs only in case, a NUL, `expected` above int32. The readers now refuse all of these and the writers cut times to the microsecond. The oracles are unchanged.
- Five broken graders passed all 10,000 cases: keyed without op, keyed without service (in `grade.go`), SQL keyed without op, one effect counted per request, `count(DISTINCT request_id)`. The generator now moves writes one part away from their key and writes second rows on a request. All five are caught.
- `spec/ledger.qnt`: three invariants on what the faults do, and the ledger clock now moves only when idle and at quiescence, so a commit at `ledger_time` is reachable and `<` fails.
- The Porcupine oracle was rewritten by its author. Mutation: 98.59 percent (70 of 71), coverage 100. The one survivor is `porcTimeout`, equivalent as above. The row limit got a test at 20,000 and 20,001.
- Fixtures have one timeline and `barrier_at` where the barrier was reached. `grader_checker.go` is gone.

### Failed on the way

- New generator shapes made the shrink tests flaky twice: a single stray row is a smaller counterexample than the duplicate they assert, and a lost key with its write moved cannot be shrunk into a duplicate. A moved write is now an option of a duplicate, and a second row is drawn last, only where it puts a key over. 500 repeats pass.
- The first `<` check of the spec passed, because settling also took a tick.

## Second half of the review, 2026-12-28

- The history row "request id outside barrier_reached" used `x`, which the uuid rule refused first, so it no longer covered its own rule. It has a canonical uuid now.
- Two shapes never reached an oracle: two rows of one request with expected 2 (OK), and one write under a wrong business_key, op or service (ruling S2, DUPLICATE and LOST). `internal/checker/fixed_test.go` runs them through all three. All agree with the brief.
- A NUL in a harness error made `history.Writer` refuse `run_end`, which left an unreadable run and no matrix for its tag. The Writer now replaces it with U+FFFD in `Error` only. An error too long for a 64 KiB line is still refused.
- The brief names two limits that give no wrong verdict: 20,000 effect rows for Porcupine, about 2,700 bytes of business_key for the SQL test harness.
- Follow-up on ab74633: `history.Writer` now cuts a `run_end` error to the 64 KiB line cap and ends it with " [cut]" (replaces the last sentence of the NUL entry above), the brief's generator paragraph names the second effect row, and `HUMAN_WRITTEN.md` has the commit.
