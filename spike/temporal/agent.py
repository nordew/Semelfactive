import asyncio
import json
import sys
import uuid
from datetime import timedelta

from agents import Agent, Runner
from temporalio import activity, workflow
from temporalio.client import Client
from temporalio.openai_agents import OpenAIAgentsPlugin
from temporalio.openai_agents.workflow import activity_as_tool
from temporalio.worker import Worker

with workflow.unsafe.imports_passed_through():
    import httpx

EPOCH = str(uuid.uuid4())


@activity.defn
async def charge(amount: int, customer: str) -> str:
    """Charge a customer."""
    info = activity.info()
    headers = {
        "X-Run": info.workflow_id,
        "Sf-Scope": info.workflow_id,
        "Sf-Step": info.activity_id,
        "Sf-Attempt": str(info.attempt),
        "Sf-Epoch": EPOCH,
    }
    async with httpx.AsyncClient(timeout=120) as http:
        body = {"amount": amount, "customer": customer}
        res = await http.post("http://double:8080/tool", json=body, headers=headers)
    return res.raise_for_status().text


@workflow.defn
class Charge:
    @workflow.run
    async def run(self, prompt: str) -> str:
        # a timeout is required by Temporal and bounds how soon a lost attempt is retried;
        # the retry policy stays at its default
        tool = activity_as_tool(charge, start_to_close_timeout=timedelta(seconds=8))
        agent = Agent(name="spike", model="gpt-4o-mini", tools=[tool])
        return (await Runner.run(agent, prompt)).final_output


async def main(command, run):
    client = await Client.connect("temporal:7233", plugins=[OpenAIAgentsPlugin()])
    async with Worker(client, task_queue=run, workflows=[Charge], activities=[charge]):
        if command == "run":
            handle = await client.start_workflow(Charge.run, "SPIKE-CHARGE cus_1 42", id=run, task_queue=run)
        else:
            # resume is a worker restart: nothing is started or signalled, only the result is awaited
            handle = client.get_workflow_handle(run)
        print(json.dumps({"final": await handle.result()}), flush=True)


if __name__ == "__main__":
    asyncio.run(main(sys.argv[1], sys.argv[2]))
