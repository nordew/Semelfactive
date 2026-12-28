# Who wrote what

As of this commit no file in this repository was written by hand by the owner.

Plan section 7 (phase 3) and section 9.2 reserved four things for the owner to type: `internal/checker/grade.go`, `internal/checker/oracle_porcupine.go`, `internal/checker/oracle.sql` and the invariants in `spec/ledger.qnt`. On 2026-12-28 the owner decided that agents write them.

What stands in for hand-writing:

- Each of the three oracles was written by a separate agent that did not read the other two oracles or the test generator.
- The three agree with the planted answer, and so with each other, on 10,000 generated cases (`make check-oracles`).
- Mutation testing of `grade.go` and `oracle_porcupine.go`: 98.59 percent efficacy (70 of 71), 100 percent mutant coverage, gate at 90 (`make mutation`). It does not mutate `oracle.sql`.
- A deliberately broken checker that counts duplicates per request id is caught against the planted answer and next to a correct oracle (`internal/checker/differential_test.go`, and the SQL form in `sql_test.go`).

The Porcupine oracle, as its author rewrote it after review, feeds Porcupine one operation per effect row of the run, partitions them by `(service, op, business_key)`, and checks each key's register for at most once and, with an audit per listed key, for at least once. Effects of one key are interchangeable, so a hand-written count would give the same verdicts: it is a second formulation of the count, not evidence that needs Porcupine.

The generator shapes and tests added after review were written by an agent that had read the oracles.

The limit: all three oracles and the generator work from the same rulings in `docs/briefs/phase-3-human.md`. A wrong ruling passes every check above. The invariants in `spec/ledger.qnt` were written by an agent that had read the oracles, so they are not independent of them.

## Commits

The commit in which each file entered the repository, written by agents at the owner's instruction of 2026-12-28:

| File | Commit |
|---|---|
| `internal/checker/grade.go` | `ab74633` |
| `internal/checker/oracle_porcupine.go` | `ab74633` |
| `internal/checker/oracle.sql` | `ab74633` |
| `spec/ledger.qnt` | `ab74633` |
