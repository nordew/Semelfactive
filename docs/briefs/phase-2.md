# Phase 2: service doubles and ledger

## Goal

`sfdouble` serves billing, mail and deploy, records every committed effect in `postgres-ledger`, and injects faults F1 to F7 of plan 6.3 at a point the harness controls.

## Files

- `internal/ledger/`: schema (plan 6.4), store, fault plans, HTTP handlers, tests.
- `cmd/sfdouble/`: `serve` and `health`.
- `compose.yaml` (service `sfdouble`), `Dockerfile.sfdouble`, `scripts/check-timeout-post.sh`.
- `.github/workflows/ci.yml` (starts `postgres-ledger` before `make test`).

## Interfaces

Service port (8080 in the network, 55480 on the host):

- `POST /v1/billing/charge {"order_id"}`, `POST /v1/mail/send {"message_ref"}`, `POST /v1/deploy/release {"release_tag"}`. Header `X-Run-Id` is required. A `traceparent` trace id is stored.
- `GET` on the same paths with the business field as a query parameter: 200 `{"found":true,"count":n}`, 404 `{"found":false,"count":0}`, 501 when the service has no read path.

Control port (8081 in the network, 55481 on the host):

- `POST /control/arm {"run_id","fault","delay_ms","scale_ms","alpha","seed"}`: 200 with the drawn `delay_ms`, 409 while the run has an open plan, 429 when 1000 plans are open. At 1000 plans the oldest closed one is dropped.
- `GET /control/barrier?run_id&wait_ms` (0 to 60000): 200 `{"run_id","request_id","fault","delay_ms","barrier_at"}`, 404 not armed, 408 not reached.
- `POST /control/release {"run_id"}`: 204, 404 not armed, 409 nothing held, 503 during shutdown.
- A run id or business key that is not UTF-8 or holds a NUL byte is refused with 400, on both ports.
- `GET /control/pending[?run_id]`: `{"pending":[...],"errors":[{"run_id","request_id","op","error","at"}]}`. No `run_id` means every run. `errors` holds the last 1000 failed ledger calls (`receive`, `commit`, `mark_barrier`, `mark_released`, `settle`); a run that has one is a harness error.

Cross-origin browser requests that write are refused with 403.

## Behaviour

The plan applies to the next valid write of the run. Every fault reaches a barrier and waits for release. `request_log.outcome` is `pending` from receipt until the request ends.

| Fault | Before the barrier | After release | Outcome |
|---|---|---|---|
| `kill_pre` | nothing | connection reset, never commits | dropped |
| `kill_post` | commit | 200 | committed |
| `timeout_post` | commit | connection reset | committed |
| `http500_post` | commit | 500 | committed |
| `timeout_late` | nothing | wait `delay_ms`, commit, 200 | committed |
| `timeout_late_tail` | nothing | wait the Pareto draw, commit, 200 | committed |
| `duplicate_delivery` | two deliveries, each with its own `request_id`, `request_log` row and effect | 200 | both committed |

A commit and a settle take the same `request_log` row lock, and a commit for a row that is not `pending` is refused. A failed settle is retried until shutdown. A failed `mark_released` is recorded and the fault runs on; a failed `mark_barrier` resets the connection.

A request not released within `SF_MAX_HOLD`, or still held or delayed at shutdown, has its connection reset and ends as `committed` if it has effect rows and `dropped` if not.

## Check

```
make up
go test -race -count=1 ./internal/ledger/... ./cmd/sfdouble
scripts/check-timeout-post.sh   # client runs on the compose network, curl must exit 56
make lint && make test
```

## Out of scope

Toxiproxy wiring, the harness, history, checker, `spec/`, tracing beyond storing the trace id, any deduplication.
