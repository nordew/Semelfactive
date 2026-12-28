# Phase 0 log

## Produced

- Go module with three `cmd/` mains and one table test each.
- `compose.yaml` with five services and a healthcheck each, `Makefile`, CI workflow, `AGENTS.md`, brief, empty `PREREGISTRATION.md` and `HUMAN_WRITTEN.md`.

## Failed on the way

- One batched shell command that wrote the files was refused by the agent harness removal safety check. Nothing in it ran. The files were written one by one with the file tool.
- Image tags `ghcr.io/shopify/toxiproxy:v2.13.0` and `ghcr.io/copilotkit/aimock:v1.62.0` do not exist. Caught by `docker manifest inspect`. The same versions exist without the `v`.

## Checks

- Tests run against a stub `run()` that returned nil: all cases failed.
- Deliberate breaks in each `run()` turned its test red. A misformatted file made `make lint` fail.
- With all five containers sent SIGSTOP, all five turned unhealthy. After SIGCONT, all five turned healthy.
- `actionlint` v1.7.12 reports 0 errors. CI itself has not run: nothing was pushed.

## Open for later phases

- The aimock image loads its bundled example fixtures (32 at startup, with errors for other files under `fixtures/examples`). Phase 1 or 5 has to mount the project's own fixtures.
- goleak is not yet a dependency: no code starts a goroutine.
