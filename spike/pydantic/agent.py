import json
import os
import sys
import uuid

import httpx
from pydantic_ai import Agent, RunContext

EPOCH = str(uuid.uuid4())
RUN = sys.argv[2]

agent = Agent("openai:gpt-4o-mini")


@agent.tool
def charge(ctx: RunContext, amount: int, customer: str) -> str:
    """Charge a customer."""
    headers = {
        "X-Run": RUN,
        "Sf-Scope": ctx.run_id,
        "Sf-Step": ctx.tool_call_id,
        "Sf-Attempt": str(ctx.retry),
        "Sf-Epoch": EPOCH,
    }
    body = {"amount": amount, "customer": customer}
    return httpx.post("http://double:8080/tool", json=body, headers=headers, timeout=120).raise_for_status().text


# bare has no persistence: "resume" is the same call again. run_id is not pinned unless asked,
# which is the fallback for a scope that changes on every rerun
result = agent.run_sync("SPIKE-CHARGE cus_1 42", run_id=RUN if os.environ.get("SF_PIN_RUN_ID") else None)
print(json.dumps({"final": result.output}), flush=True)
