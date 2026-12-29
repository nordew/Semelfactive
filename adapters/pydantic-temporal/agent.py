"""Pydantic AI on Temporal: the worker and its starter in one process."""

import asyncio
import os

from pydantic_ai import Agent
from pydantic_ai.durable_exec.temporal import PydanticAIPlugin, PydanticAIWorkflow, TemporalDurability
from temporalio import workflow
from temporalio.client import Client, WorkflowFailureError
from temporalio.common import WorkflowIDReusePolicy
from temporalio.exceptions import WorkflowAlreadyStartedError
from temporalio.worker import Worker

with workflow.unsafe.imports_passed_through():
    import httpx

# the activity configuration and retry policy stay at the library's defaults
agent = Agent("openai:gpt-4o-mini", name="sf", capabilities=[TemporalDurability()])


async def post(path, body):
    async with httpx.AsyncClient(timeout=float(os.environ["SF_CLIENT_TIMEOUT"])) as http:
        res = await http.post(os.environ["SF_SERVICE_URL"] + path, json=body, headers={"X-Run-Id": os.environ["SF_RUN_ID"]})
    return res.raise_for_status().text


@agent.tool_plain
async def charge(order_id: str) -> str:
    """Charge the customer for an order."""
    return await post("/v1/billing/charge", {"order_id": order_id})


@agent.tool_plain
async def send(message_ref: str) -> str:
    """Send a message."""
    return await post("/v1/mail/send", {"message_ref": message_ref})


@agent.tool_plain
async def release(release_tag: str) -> str:
    """Release a build."""
    return await post("/v1/deploy/release", {"release_tag": release_tag})


@workflow.defn
class Task(PydanticAIWorkflow):
    __pydantic_ai_agents__ = [agent]

    @workflow.run
    async def run(self, prompt: str) -> list[str]:
        result = await agent.run(prompt)
        return [p.part_kind for m in result.all_messages() for p in m.parts if p.part_kind in ("tool-return", "retry-prompt")]


async def main():
    run = os.environ["SF_RUN_ID"]
    client = await Client.connect(os.environ["SF_TEMPORAL_ADDR"], plugins=[PydanticAIPlugin()])
    async with Worker(client, task_queue=run, workflows=[Task]):
        try:
            handle = await client.start_workflow(
                Task.run, os.environ["SF_PROMPT"], id=run, task_queue=run,
                id_reuse_policy=WorkflowIDReusePolicy.REJECT_DUPLICATE,
            )
        except WorkflowAlreadyStartedError:
            # resume is the restarted worker: the workflow is only awaited
            handle = client.get_workflow_handle_for(Task.run, run)
        try:
            kinds = await handle.result()
        except WorkflowFailureError as err:
            print(err.cause)
            kinds = []
    ok = kinds and all(k == "tool-return" for k in kinds)
    print("report=success" if ok else "report=failure")


if __name__ == "__main__":
    asyncio.run(main())
