# Phase 2 log

No blocker. CI has not run: nothing was pushed.

## Open

- Where in the topology F7 is injected (plan 6.3 names the proxy, the double does it here) is a question for the owner.

## Produced

`internal/ledger`, `cmd/sfdouble serve|health`, compose service `sfdouble`, `scripts/check-timeout-post.sh`. pgx resolved to v5.14.1. The behaviour table and the API are in `docs/briefs/phase-2.md`.

## Decisions

- F7 is recorded as two received requests: two `request_id`s, two `request_log` rows, one effect each.
- F5 and F6 count the delay from release, which matches `last_release + max_bound` in plan 6.5. The draw is returned by arm and barrier. The schema has no column for it, so the harness must write it to the history.
- F6: `scale_ms / u^(1/alpha)` with `u` from `PCG(seed, 0)`, truncated to ms, capped at 1 h.
- `outcome` stays `pending` while a request is held, even if its effect is already committed. It is then set from the `effect` table, at the end of the request and at start for leftovers.
- A client disconnect changes nothing. Only release, `SF_MAX_HOLD` or shutdown ends a held request.
- Read path is per service and fixed at start (`SF_READ_*`), not per run.
- `payload_hash` is SHA-256 of the raw body.

## For later phases

- On `timeout_post` a client on the compose network gets a reset (curl exit 56). Through the published host port it gets an empty reply (52). What a client behind toxiproxy sees is not checked.
- One ledger takes one `sfdouble`: start-up settles every pending row.
- A failed settle is retried until shutdown; while the database stays down the row stays `pending`.
- Ledger errors are in memory, the last 1000 across runs. A restart of `sfdouble` loses them.
- Not verified: an `INSERT` from a killed `sfdouble` that lands after the next process ran `SettleAll` stays `pending` until another restart.
- An armed plan that never gets a write cannot be disarmed. 1000 of them make `arm` answer 429 until restart.

## Failed on the way

- A held post-commit request answered 500 on shutdown. The shutdown test caught it.
- `make up` did not rebuild an existing image; `pull_policy: build` fixes it.
- The first deliberate break for the shutdown test did not touch `Close`, so the test stayed green. With `Close` emptied it fails.

## Review fixes

- A commit that stalled past the 10 s timeout could land after its row was settled as `dropped`. Commit and settle now serialize on the row lock.
- A row could stay `pending` until restart: the settle is now queued before `Receive`, logs a missing row as `dropped` so a late insert is refused, and is retried.
- Also: ledger errors on `/control/pending`, a failed `mark_released` no longer cancels a late commit, database timeouts on reads, cross-origin protection, a plan cap, a reset-only assertion, the CI database step, pinned actions, a body limit in the spike double.

Second review: run ids and business keys that Postgres cannot store are refused before they reach a plan or a retry, release answers 503 during shutdown, `Commit` takes one effect, and the test rig drops schemas left by runs that died before cleanup.

## Checks

`make up` shows six healthy services, `make lint` and `make test` pass, the script exits 0. A request held for 40 s on the built image still got its 200. `-count=10` is green for `internal/ledger` and `cmd/sfdouble`, `make test` passed against a ledger-only stack as CI will start it, and actionlint v1.7.12 is clean. Each new test failed under a deliberate break, including a leaked goroutine under goleak in both packages.
