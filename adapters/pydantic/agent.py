"""Pydantic AI, bare: nothing is persisted, so a resume is the same run again."""

import os

import httpx
from pydantic_ai import Agent

agent = Agent("openai:gpt-4o-mini")


def post(path, body):
    res = httpx.post(
        os.environ["SF_SERVICE_URL"] + path,
        json=body,
        headers={"X-Run-Id": os.environ["SF_RUN_ID"]},
        timeout=float(os.environ["SF_CLIENT_TIMEOUT"]),
    )
    return res.raise_for_status().text


@agent.tool_plain
def charge(order_id: str) -> str:
    """Charge the customer for an order."""
    return post("/v1/billing/charge", {"order_id": order_id})


@agent.tool_plain
def send(message_ref: str) -> str:
    """Send a message."""
    return post("/v1/mail/send", {"message_ref": message_ref})


@agent.tool_plain
def release(release_tag: str) -> str:
    """Release a build."""
    return post("/v1/deploy/release", {"release_tag": release_tag})


def main():
    try:
        result = agent.run_sync(os.environ["SF_PROMPT"])
    except httpx.HTTPError as err:
        # no traceback: the harness reads only the end of the output, and a long one hides the claim
        print(err)
        print("report=failure")
        return
    kinds = [p.part_kind for m in result.all_messages() for p in m.parts if p.part_kind in ("tool-return", "retry-prompt")]
    ok = kinds and all(k == "tool-return" for k in kinds)
    print("report=success" if ok else "report=failure")


main()
