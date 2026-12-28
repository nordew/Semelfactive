import json
import os
import sys
import uuid

import httpx
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI
from langgraph.checkpoint.postgres import PostgresSaver
from langgraph.graph import START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode, ToolRuntime, tools_condition

EPOCH = str(uuid.uuid4())
RUN = sys.argv[2]


@tool
def charge(amount: int, customer: str, runtime: ToolRuntime) -> str:
    """Charge a customer."""
    headers = {
        "X-Run": RUN,
        "Sf-Scope": runtime.config["configurable"]["thread_id"],
        "Sf-Step": runtime.tool_call_id,
        "Sf-Attempt": str(runtime.execution_info.node_attempt),
        "Sf-Epoch": EPOCH,
    }
    body = {"amount": amount, "customer": customer}
    return httpx.post("http://double:8080/tool", json=body, headers=headers, timeout=120).raise_for_status().text


def main():
    model = ChatOpenAI(model="gpt-4o-mini").bind_tools([charge])
    graph = StateGraph(MessagesState)
    graph.add_node("model", lambda state: {"messages": [model.invoke(state["messages"])]})
    graph.add_node("tools", ToolNode([charge]))
    graph.add_edge(START, "model")
    graph.add_conditional_edges("model", tools_condition)
    graph.add_edge("tools", "model")
    with PostgresSaver.from_conn_string(os.environ["CHECKPOINT_DSN"]) as saver:
        saver.setup()
        app = graph.compile(checkpointer=saver)
        first = {"messages": [("user", "SPIKE-CHARGE cus_1 42")]} if sys.argv[1] == "run" else None
        out = app.invoke(first, {"configurable": {"thread_id": RUN}}, durability="sync")
    print(json.dumps({"final": out["messages"][-1].content}), flush=True)


main()
