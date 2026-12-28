# Phase 1: spikes that can kill the plan

## Goal

Answer four questions for each of the four runtimes before phase 2 builds on them:

1. Can aimock drive one scripted tool call?
2. Does hold-and-signal plus `docker kill -s KILL` land where intended, 50 times out of 50?
3. Does the runtime resume after the kill with a documented call?
4. Do the identity fields of plan 6.7 reach the tool?

Any no gets a written fallback.

## Files

- `spike/` (throwaway): `run.sh`, `harness.py`, `double/`, `fixtures/`, one directory per runtime with `agent.py`, `pyproject.toml`, `uv.lock`, `Dockerfile`, `compose.yaml`.
- `spike/results/` (per-iteration JSONL), `spike/identity/` (header fixtures for phase 9).
- `docs/briefs/phase-1.md`, `docs/agentlog/phase-1.md`.

## Interfaces

- Versions: `langgraph` 1.3.6, `temporalio` 1.38.0 with `temporalio-openai-agents` 2.0.0 and `openai-agents>=0.22,<0.25`, `claude-agent-sdk` 0.2.205, `pydantic-ai` 2.84.0. uv 0.14.0, one lock per runtime.
- Double: `POST /tool`, `POST /control/arm {"run","mode":"kill_pre"|"kill_post"}`, `GET /control/barrier?run&wait_ms`, `POST /control/release?run`, `GET /control/records?run`. Not `sfdouble`.
- Adapter CLI: `agent.py run <id>` and `agent.py resume <id>`. Headers: `Sf-Scope`, `Sf-Step`, `Sf-Attempt`, `Sf-Epoch`.
- Claude runs only in a container on an internal network with a dummy key, `ANTHROPIC_BASE_URL` set to aimock and a volume for HOME.

## Check

```
spike/run.sh <runtime> aimock
spike/run.sh <runtime> kill 50 kill_post
spike/run.sh <runtime> kill 50 kill_pre
spike/run.sh <runtime> identity
SF_KILL_AFTER=transcript spike/run.sh claude identity
spike/run.sh <runtime> count
spike/run.sh claude sweep 5
spike/run.sh claude offline
SF_KILL_AFTER=transcript spike/run.sh claude kill 50 kill_post
SF_KILL_AFTER=transcript spike/run.sh claude kill 50 kill_pre
make lint && make test
spike/run.sh <runtime> down
```

## Out of scope

`sfdouble`, the ledger schema, toxiproxy, the gateway, the `adapters/` directory, dedup or changed retry defaults, real model providers, and every file from phase 0.
