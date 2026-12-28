# Phase 0: bootstrap

## Goal

A Go repo with a five-service local stack, lint and test commands, and CI, so that later phases start from something that runs.

## Files to touch

- `go.mod`, `go.sum`
- `cmd/sf`, `cmd/sfgate`, `cmd/sfdouble`
- `compose.yaml`, `Makefile`, `.gitignore`
- `.github/workflows/ci.yml`
- `AGENTS.md`, `PREREGISTRATION.md` (empty), `HUMAN_WRITTEN.md` (empty)
- `docs/briefs/phase-0.md`, `docs/agentlog/phase-0.md`

## Interfaces

- Module path `github.com/nordew/semelfactive`, Go 1.27.5.
- Binaries: `sf` (harness and checker CLI), `sfgate` (gateway), `sfdouble` (service doubles). No subcommands exist yet, so `run()` returns an error for any input.
- Services: `postgres-intent` and `postgres-ledger` (PostgreSQL 19.0, two separate instances, so that a gateway bug cannot touch the grading truth), `toxiproxy` (2.13.0), `jaeger` (2.23.0, OTLP), `aimock` (1.62.0, https://github.com/CopilotKit/aimock).
- `Makefile` targets: `up` (waits for health), `down`, `lint`, `test`.
- Phase 4 runs stacks in parallel by compose project name: no `container_name`, host ports bound to 127.0.0.1 and overridable by env var. Port 55436 is taken on the build machine.
- golangci-lint v2.16.0, goleak v1.3.0.
- Containers run on OrbStack through the normal docker CLI.

## Check

```
make down; make up && make test && make lint
docker compose ps
```

Both exit 0 and `docker compose ps` shows five healthy services. CI is green on the first push.

## Out of scope

Pushing, service doubles, the ledger schema, fault plans, toxiproxy proxies, scripted model fixtures, adapters, and every file in the trust boundary (see `AGENTS.md`).
