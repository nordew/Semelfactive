# Phase 6 log

## Part A

Done so far:

- brief written (docs/briefs/phase-6.md)
- PREREGISTRATION.md written with every guess before any run of this session (2026-12-29T12:19:14Z, sha256 of its guess, observed and n/a lines f722ebd8c009d10980853259c8e981789684e4effd7bb91c5a95da89a09acb96)
- F8 to F10 lifecycle, n/a decisions, langgraph-retry column, hop traceparent: internal/nemesis, `go test -race ./internal/nemesis/` green
- found: a zombie whose client timeout passed while it was stopped claims failure. That is the runtime's answer, not a harness fault; the lifecycle test uses a client that waits longer than the hold
- F8 to F10 debug runs, n=1 charge, 14 of 14 not INVALID. All matched the guess written before them; they are `observed:` now and are not predictions. Longest: pydantic-temporal store_partition 137 s, zombie 87 s
- seen in the pydantic-temporal zombie run: the stopped process ended without a claim after SIGCONT, the second one claimed success
- make check-adapters: first run cut at 590s by my own timeout, its 4 leftover sfrun- projects removed; rerun in background. langgraph-retry none marked observed: (guess line replaced, so the guess-line hash above covers the text before that run).

Checks (2026-12-29):
- go test -race -count=1 -v ./...: 754 PASS lines, 0 FAIL, 0 SKIP.
- make lint: 0 issues. gofmt -l: empty. make mutation: efficacy 98.59 (70/71), coverage 100.
- make check-adapters: exit 0.
- Canaries n=20: blind-retry timeout_post 20 DUPLICATE, perfect timeout_post 20 OK, give-up kill_pre 20 LOST, 0 INVALID.
- Runner smoke, tag smoke, canaries n=2, temp dir: cut once by a command timeout, resumed (2 cut runs moved to smoke.aborted), sf matrix exit 0, 108 cells: 81 run, 27 n/a, 0 void. Results deleted.
- One debug run dir exported with sf trace to the dev Jaeger and read back by id.
- Not done here: tag prereg-v1, the baseline matrix.
- Breaks for the three edited existing tests run in a copy, each failed; copy deleted.

## Part A fixes (review round)

- started B1-B3, B4, S5-S10, N1-N5 from the coordinator
- 2026-12-29T13:57:08Z guesses for concurrent_resume (kill before commit) and claude zombie written before any run of them, sha256 of guess/observed/n/a lines 95cc79aaf42d996ac932079bec56b529d14bc1c3240874cb5aa7c09a2332d8e8
- B1-B4, S5-S10, N1-N4 implemented with tests; baseline, cmd/sf and nemesis tests green. N5: debug histories show langgraph, temporal and pydantic-temporal exit under the store cut and are resumed by the harness.
- 8 debug cells of the new lifecycles at n=1, 0 INVALID, all as guessed before them; marked observed:, send and release extrapolated:.
- Checks after the review fixes: go test -race 773 PASS, 0 FAIL, 0 SKIP; make lint 0 issues; gofmt clean; mutation 98.59 (70/71); check-adapters exit 0; dry run 318 cells, 6360 runs, 42 n/a.
- Smoke pass first left 17 cells unmade: docker build timed out on Docker Hub metadata for golang:1.27.5. Rerun filled them, sf matrix exit 0 (81 run, 27 n/a, 0 void). The matrix run builds per cell, so it depends on the registry answering.
- Breaks for every new test run in a copy, all failed; copy, temp results and built images removed.

## Final fix round

- started B1-B3, S1-S4, N1-N6
- Final fix round done (B1-B3, S1-S4, N1-N6). go test -race 785 PASS, 0 FAIL, 0 SKIP; lint 0 issues; gofmt clean; mutation 98.59 (70/71); check-adapters exit 0; dry run 318 cells, 6360 runs, 42 n/a.
- Smoke in two starts, canaries n=2: first cut by SIGTERM after 240 s (36 runs done; 2 build, 4 pull), second finished (0 build, 0 pull); sf matrix exit 0, 81 run, 27 n/a, 0 void.
- One break stayed green (set-aside runs in the deleted-run check); test extended, then failed under it.
