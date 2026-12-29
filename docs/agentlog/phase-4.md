# Phase 4 log

## What landed

`sf run` (lifecycle, parallel slots as `sfrun-` compose projects), `sf hop`, `internal/nemesis`, three canaries, ledger snapshot and clock, `Dockerfile.sfrun`. Settings, topology and the expected table are in `docs/briefs/phase-4.md`.

`canary-perfect` is a calibration instrument, not a model of a real runtime: it reads the double's control API, which no real runtime has.

## Changed by the owner's ruling on F7

The double no longer delivers twice. Its `duplicate_delivery` plan holds the armed write before the commit and commits it once; the hop makes the second delivery. Changed tests in `internal/ledger`:

- `double_test.go`: `TestDuplicateDelivery_WhenArmed_RecordsTwoDeliveriesWithOneEffectEach` became `..._HoldsBeforeTheCommitAndCommitsOnce`.
- `failure_test.go`: the rows `second delivery receive` and `second delivery commit` had no second delivery left to break. Replaced by `duplicate_delivery barrier` and `duplicate_delivery commit`. The table's unused `skip` column is gone.

The comment in `spec/ledger.qnt` says the same. No invariant or checker file changed.

## Found

- Through toxiproxy the double's connection reset reaches the runtime as an orderly close with no bytes. Measured with a raw socket: `sfdouble:8080` gives "Connection reset by peer", `toxiproxy:8667` and `toxiproxy:8666` give end of file. The outcome is still unknown to the caller, but plan 6.3 F3 says "connection reset". A runtime that tells a reset from a close would see the latter.
- `compose down --remove-orphans` leaves containers made with `docker create`. `Stack.Down` removes the project's containers first.
- A harness killed with SIGKILL removes nothing. Its projects are the ones named `sfrun-*`, and its unfinished run has no `run_end`, so `rescore` refuses the tag.
- The kill window is measured on the container clock (`barrier_at` of the double against the ledger's clock). Both come from one kernel.

## Open for phase 5

- F8 to F10 have actions (`Toxiproxy.Cut`/`Restore`, `Docker.Pause`/`Continue`, `Docker.StartTogether`) but no end-to-end cell, and the `Runtime` interface does not expose its container to them yet.
- `ContainerColumn.Confirm` is where the Claude column waits for the `tool_use` id in the transcript. Its `Window` must exceed that wait.
- `go test ./...` now needs a docker daemon for `internal/nemesis`, which builds the `sfrun-sfdouble` and `sfrun-tools` images and leaves them, one tag per image id. CI runs it through `make test` with no workflow change. Not yet run on the Linux runner.

## Review round

- Run ids are random. Before, they repeated across tags, and a shared double still held the ledger errors of an earlier run under the same id.
- Faults the runtime is meant to see now have the kill's time bound at release.
- Runtimes are on their own internal network. Images are used by id. The hop listens on loopback by default.
- The containerd image store drops an image as soon as its tag moves, and build attestations gave equal builds unequal ids. Hence `--provenance=false` and one tag per id. `--provenance` needs buildx.
- `sf rescore` still exits 0 on a void cell. Exiting non-zero contradicts three phase 3 tests that rescore canary-perfect tags holding wrong verdicts: `TestRescore_WhenRunAgain_RewritesTheMatrixAndReportsWhatChanged`, `TestRescore_WhenTheFixtureTagIsGradedByTheChecker_WritesNothingUntilEveryRunCanBeGraded`, `TestGrade_WhenBothDumpFilesAreEmpty_ReachesTheGrader`. Needs a decision.
- Not done on purpose: pinning images by digest.
