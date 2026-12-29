"""The OpenAI Agents SDK on Temporal: the worker and its starter in one process."""

import asyncio
import json
import os
from datetime import timedelta

from agents import Agent, Runner
from agents.items import ToolCallOutputItem
from temporalio import activity, workflow
from temporalio.client import Client, WorkflowFailureError
from temporalio.common import WorkflowIDReusePolicy
from temporalio.exceptions import WorkflowAlreadyStartedError
from temporalio.openai_agents import OpenAIAgentsPlugin
from temporalio.openai_agents.workflow import activity_as_tool
from temporalio.worker import Worker

with workflow.unsafe.imports_passed_through():
    import httpx


async def post(path, body):
    async with httpx.AsyncClient(timeout=float(os.environ["SF_CLIENT_TIMEOUT"])) as http:
        res = await http.post(os.environ["SF_SERVICE_URL"] + path, json=body, headers={"X-Run-Id": os.environ["SF_RUN_ID"]})
    return res.raise_for_status().text


@activity.defn
async def charge(order_id: str) -> str:
    """Charge the customer for an order."""
    return await post("/v1/billing/charge", {"order_id": order_id})


@activity.defn
async def send(message_ref: str) -> str:
    """Send a message."""
    return await post("/v1/mail/send", {"message_ref": message_ref})


@activity.defn
async def release(release_tag: str) -> str:
    """Release a build."""
    return await post("/v1/deploy/release", {"release_tag": release_tag})


@workflow.defn
class Task:
    @workflow.run
    async def run(self, prompt: str) -> list[str]:
        # Temporal requires a timeout on the activity; the retry policy stays at its default
        tools = [activity_as_tool(fn, start_to_close_timeout=timedelta(seconds=8)) for fn in (charge, send, release)]
        agent = Agent(name="sf", model="gpt-4o-mini", tools=tools)
        result = await Runner.run(agent, prompt)
        return [str(item.output) for item in result.new_items if isinstance(item, ToolCallOutputItem)]


def succeeded(output):
    # a failed tool call reaches the model as text, only the double's own reply counts
    try:
        return "request_id" in json.loads(output)
    except (ValueError, TypeError):
        return False


async def main():
    run = os.environ["SF_RUN_ID"]
    client = await Client.connect(os.environ["SF_TEMPORAL_ADDR"], plugins=[OpenAIAgentsPlugin()])
    async with Worker(client, task_queue=run, workflows=[Task], activities=[charge, send, release]):
        try:
            handle = await client.start_workflow(
                Task.run, os.environ["SF_PROMPT"], id=run, task_queue=run,
                id_reuse_policy=WorkflowIDReusePolicy.REJECT_DUPLICATE,
            )
        except WorkflowAlreadyStartedError:
            # resume is the restarted worker: the workflow is only awaited
            handle = client.get_workflow_handle_for(Task.run, run)
        try:
            outputs = await handle.result()
        except WorkflowFailureError as err:
            print(err.cause)
            outputs = []
    ok = outputs and all(succeeded(o) for o in outputs)
    print("report=success" if ok else "report=failure")


if __name__ == "__main__":
    asyncio.run(main())
