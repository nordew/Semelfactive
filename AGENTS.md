# AGENTS.md

Instructions for coding agents working in this repo.

## Layout

```
cmd/sf  cmd/sfgate  cmd/sfdouble
internal/ledger      doubles' store and fault plans
internal/history     event types, JSONL reader and writer
internal/checker     grade.go (under 300 lines), oracle_porcupine.go, oracle.sql
internal/nemesis     docker and toxiproxy actions, run lifecycle
internal/baseline    preregistered grid, matrix runner
internal/gateway     intent store, state machine, proxy, reconcilers, identity
spec/                intent.qnt, ledger.qnt
adapters/<column>/   pyproject.toml, uv.lock, agent.py, Dockerfile
canaries/            three Go runtimes
tasks/               task definitions with expected effects
results/<run-tag>/   histories, ledger dumps, matrix.jsonl
report/              Quarto sources
docs/briefs/         one cold-start brief per phase
docs/agentlog/       one entry per phase
PREREGISTRATION.md  AGENTS.md  HUMAN_WRITTEN.md
```

Directories appear when the phase that needs them lands.

## Trust boundary

These are agent-written by the owner's decision of 2026-12-28 (`HUMAN_WRITTEN.md`):

- `internal/checker/grade.go`
- `internal/checker/oracle_porcupine.go`
- `internal/checker/oracle.sql`
- the invariants in `spec/ledger.qnt`

A change to any of them needs `make check-oracles` and `make mutation` green, `make spec` for the spec, and a note in the phase's agentlog. Do not change two oracles from one reading of each other: their value is that they were written apart.

## Every phase

- Start from `docs/briefs/phase-N.md`.
- Write the failing check first.
- `gofmt`, `go vet`, `golangci-lint run`, `go test -race ./...` green before done.
- Append a `docs/agentlog/phase-N.md` entry when done.

## Commands

- `make up` starts the stack and waits until every service is healthy.
- `make down` stops it and deletes its data.
- `make lint` runs the gofmt check, go vet and golangci-lint (v2.16.0).
- `make check-oracles` runs the phase 3 check: `go test -count=1 ./internal/checker/... -rapid.checks=10000`.
- `make mutation` runs gremlins v0.10.2 on `internal/checker` with a 90 percent gate. Needs `make up`.
- `make spec` typechecks `spec/ledger.qnt` and checks its invariants by random simulation (Quint 0.35.1 through `npx`, needs node). Not in CI.
- `make test` runs `go test -race -count=1 ./...`. It needs `make up` first: the ledger and checker tests fail without `postgres-ledger` (DSN in `SF_LEDGER_DSN`).
- `make test` needs a docker daemon: `internal/nemesis` builds images and runs its own `sfrun-` compose projects.
- `go test` also needs `python3`. `make check-adapters` builds the adapter images and runs the phase 5 check on every adapter column (some minutes, not in CI).
- `scripts/check-timeout-post.sh` commits one charge under `timeout_post` against the running stack and checks the ledger.

Host ports bind to 127.0.0.1. Override them with `SF_PG_INTENT_PORT` (55440), `SF_PG_LEDGER_PORT` (55441), `SF_TOXIPROXY_PORT` (8474), `SF_JAEGER_UI_PORT` (16686), `SF_OTLP_GRPC_PORT` (4317), `SF_OTLP_HTTP_PORT` (4318), `SF_AIMOCK_PORT` (4010), `SF_DOUBLE_PORT` (55480), `SF_DOUBLE_CONTROL_PORT` (55481). `sfdouble` reads `SF_READ_BILLING`, `SF_READ_MAIL`, `SF_READ_DEPLOY` (`immediate`, `eventual:<lag>` or `none`) and `SF_MAX_HOLD` (10m). Do not set `container_name`: parallel runs are separated by compose project name.

## Go

Google Go Style is the baseline.

- Errors are lowercase, with no "failed to" prefix.
- No `init()`, no global state, no panic in library code.
- `main()` stays thin and calls `run() error`.
- Tests use testify: `require` for fatal checks, `assert` for the rest. Names read `TestThing_WhenX_DoesY`.
- Leak checks use goleak v1.3.0.
- Comments say why, never what.
- Plain punctuation only.
