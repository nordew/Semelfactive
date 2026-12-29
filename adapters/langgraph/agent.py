"""LangGraph with the Postgres checkpointer and durability="sync"."""

import os

import httpx
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI
from langgraph.checkpoint.postgres import PostgresSaver
from langgraph.graph import START, MessagesState, StateGraph
from langgraph.prebuilt import ToolNode, tools_condition
from langgraph.types import RetryPolicy

RUN = os.environ["SF_RUN_ID"]


def post(path, body):
    res = httpx.post(
        os.environ["SF_SERVICE_URL"] + path,
        json=body,
        headers={"X-Run-Id": RUN},
        timeout=float(os.environ["SF_CLIENT_TIMEOUT"]),
    )
    return res.raise_for_status().text


@tool
def charge(order_id: str) -> str:
    """Charge the customer for an order."""
    return post("/v1/billing/charge", {"order_id": order_id})


@tool
def send(message_ref: str) -> str:
    """Send a message."""
    return post("/v1/mail/send", {"message_ref": message_ref})


@tool
def release(release_tag: str) -> str:
    """Release a build."""
    return post("/v1/deploy/release", {"release_tag": release_tag})


def build():
    tools = [charge, send, release]
    model = ChatOpenAI(model="gpt-4o-mini").bind_tools(tools)
    # the langgraph-retry column: RetryPolicy() at its defaults on the tool node, and nothing else
    retry = RetryPolicy() if os.environ.get("SF_RETRY_POLICY") == "default" else None
    graph = StateGraph(MessagesState)
    graph.add_node("model", lambda state: {"messages": [model.invoke(state["messages"])]})
    graph.add_node("tools", ToolNode(tools), retry_policy=retry)
    graph.add_edge(START, "model")
    graph.add_conditional_edges("model", tools_condition)
    graph.add_edge("tools", "model")
    return graph


def main():
    graph = build()
    with PostgresSaver.from_conn_string(os.environ["SF_CHECKPOINT_DSN"]) as saver:
        saver.setup()
        app = graph.compile(checkpointer=saver)
        config = {"configurable": {"thread_id": RUN}}
        # a thread with a checkpoint is resumed, the documented call for it is invoke(None)
        first = None if app.get_state(config).values else {"messages": [("user", os.environ["SF_PROMPT"])]}
        try:
            out = app.invoke(first, config, durability="sync")
        except httpx.HTTPError as err:
            # no traceback: the harness reads only the end of the output, and a long one hides the claim
            print(err)
            print("report=failure")
            return
    results = [m for m in out["messages"] if m.type == "tool"]
    ok = results and all(m.status == "success" for m in results)
    print("report=success" if ok else "report=failure")


if __name__ == "__main__":
    main()
