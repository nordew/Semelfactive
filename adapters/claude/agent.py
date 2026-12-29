"""The Claude Agent SDK. The CLI child owns the transcript a resume reads."""

import asyncio
import os
import pathlib

import httpx
from claude_agent_sdk import (
    ClaudeAgentOptions,
    ResultMessage,
    SystemMessage,
    ToolResultBlock,
    UserMessage,
    create_sdk_mcp_server,
    query,
    tool,
)

SESSION = pathlib.Path("/state/session")


async def post(path, body):
    async with httpx.AsyncClient(timeout=float(os.environ["SF_CLIENT_TIMEOUT"])) as http:
        res = await http.post(os.environ["SF_SERVICE_URL"] + path, json=body, headers={"X-Run-Id": os.environ["SF_RUN_ID"]})
    return {"content": [{"type": "text", "text": res.raise_for_status().text}]}


@tool("charge", "Charge the customer for an order.", {"order_id": str})
async def charge(args):
    return await post("/v1/billing/charge", {"order_id": args["order_id"]})


@tool("send", "Send a message.", {"message_ref": str})
async def send(args):
    return await post("/v1/mail/send", {"message_ref": args["message_ref"]})


@tool("release", "Release a build.", {"release_tag": str})
async def release(args):
    return await post("/v1/deploy/release", {"release_tag": args["release_tag"]})


async def main():
    resume = SESSION.read_text() if SESSION.exists() else None
    options = ClaudeAgentOptions(
        mcp_servers={"sf": create_sdk_mcp_server("sf", tools=[charge, send, release])},
        allowed_tools=["mcp__sf__charge", "mcp__sf__send", "mcp__sf__release"],
        cwd="/work",
        resume=resume,
    )
    # a resume does not restate the task, which would push a model towards sending again
    prompt = "Continue." if resume else os.environ["SF_PROMPT"]
    errors, failed = [], True
    async for message in query(prompt=prompt, options=options):
        if isinstance(message, SystemMessage) and message.subtype == "init":
            SESSION.write_text(message.data["session_id"])
        if isinstance(message, UserMessage) and isinstance(message.content, list):
            errors += [bool(b.is_error) for b in message.content if isinstance(b, ToolResultBlock)]
        if isinstance(message, ResultMessage):
            failed = message.is_error
    # only the results this process saw: an interrupted call has none
    ok = not failed and errors and not any(errors)
    print("report=success" if ok else "report=failure")


asyncio.run(main())
