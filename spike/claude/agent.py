import asyncio
import json
import pathlib
import sys
import uuid

import httpx
from claude_agent_sdk import (
    ClaudeAgentOptions,
    HookMatcher,
    ResultMessage,
    SystemMessage,
    create_sdk_mcp_server,
    query,
    tool,
)

EPOCH = str(uuid.uuid4())
RUN = sys.argv[2]
SESSION_FILE = pathlib.Path("/state") / f"{RUN}.session"
TOOL = "mcp__spike__charge"


@tool("charge", "Charge a customer.", {"amount": int, "customer": str})
async def charge(args):
    headers = {
        "X-Run": RUN,
        "Sf-Scope": args["sf_session_id"],
        "Sf-Step": args["sf_tool_use_id"],
        "Sf-Epoch": EPOCH,
    }
    async with httpx.AsyncClient(timeout=120) as http:
        body = {"amount": args["amount"], "customer": args["customer"]}
        res = await http.post("http://double:8080/tool", json=body, headers=headers)
    return {"content": [{"type": "text", "text": res.raise_for_status().text}]}


async def add_identity(data, tool_use_id, context):
    # the handler gets arguments only, so the ids travel inside them
    return {
        "hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "allow",
            "updatedInput": {**data["tool_input"], "sf_session_id": data["session_id"], "sf_tool_use_id": tool_use_id},
        }
    }


async def main(command):
    options = ClaudeAgentOptions(
        mcp_servers={"spike": create_sdk_mcp_server("spike", tools=[charge])},
        allowed_tools=[TOOL],
        hooks={"PreToolUse": [HookMatcher(matcher=TOOL, hooks=[add_identity])]},
        cwd="/work",
        resume=SESSION_FILE.read_text() if command == "resume" else None,
    )
    prompt = "SPIKE-CHARGE cus_1 42" if command == "run" else "Continue."
    async for message in query(prompt=prompt, options=options):
        if isinstance(message, SystemMessage) and message.subtype == "init":
            SESSION_FILE.write_text(message.data["session_id"])
            print(json.dumps({"session_id": message.data["session_id"]}), flush=True)
        if isinstance(message, ResultMessage):
            print(json.dumps({"final": message.result, "is_error": message.is_error}), flush=True)


asyncio.run(main(sys.argv[1]))
