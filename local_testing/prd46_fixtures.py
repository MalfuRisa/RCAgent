"""Scripted model and recorded tool schemas used by the PRD46 replay."""

import copy
import json
from pathlib import Path

from langchain_core.messages import AIMessageChunk


FIXTURES = Path(__file__).resolve().parent / "fixtures"

NATIVE_DEFS = {
    item["function"]["name"]: item
    for item in json.loads(
        (FIXTURES / "native_phase5_tools.json").read_text(encoding="utf-8-sig")
    )
}


BUSINESS_DEFS = {
    "insights_catalog": {
        "type": "function",
        "function": {
            "name": "insights_catalog",
            "description": "business catalog",
            "parameters": {
                "type": "object",
                "additionalProperties": False,
                "properties": {"query": {"type": "string"}},
            },
        },
    },
    "insights_query_metrics": {
        "type": "function",
        "function": {
            "name": "insights_query_metrics",
            "description": "business metric rows",
            "parameters": {
                "type": "object",
                "additionalProperties": False,
                "required": ["plans"],
                "properties": {
                    "plans": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "additionalProperties": False,
                            "required": ["datasetId"],
                            "properties": {
                                "datasetId": {"type": "string"},
                                "metrics": {
                                    "type": "array",
                                    "items": {"type": "string"},
                                },
                                "filters": {
                                    "type": "array",
                                    "items": {"type": "object"},
                                },
                                "limit": {"type": "integer"},
                            },
                        },
                    },
                    "time": {
                        "type": "object",
                        "additionalProperties": False,
                        "required": ["start", "end"],
                        "properties": {
                            "start": {"type": "integer"},
                            "end": {"type": "integer"},
                            "tzOffsetMinutes": {"type": "integer"},
                        },
                    },
                    "chartFormat": {"type": "string"},
                },
            },
        },
    },
    "insights_metric_history": {
        "type": "function",
        "function": {
            "name": "insights_metric_history",
            "description": "business minute history",
            "parameters": {
                "type": "object",
                "additionalProperties": False,
                "required": ["datasetId", "client", "server", "metrics"],
                "properties": {
                    "datasetId": {"type": "string"},
                    "client": {"type": "string"},
                    "server": {"type": "string"},
                    "metrics": {
                        "type": "array",
                        "items": {"type": "string"},
                    },
                    "time": {
                        "type": "object",
                        "additionalProperties": False,
                        "required": ["start", "end"],
                        "properties": {
                            "start": {"type": "integer"},
                            "end": {"type": "integer"},
                            "tzOffsetMinutes": {"type": "integer"},
                        },
                    },
                    "chartFormat": {"type": "string"},
                },
            },
        },
    },
}


def chunk(text="", calls=(), finish="stop"):
    return AIMessageChunk(
        content=text,
        tool_call_chunks=[
            {"name": name, "args": json.dumps(args), "id": cid, "index": i}
            for i, (cid, name, args) in enumerate(calls)
        ],
        response_metadata={"finish_reason": finish},
        usage_metadata={"input_tokens": 10, "output_tokens": 4, "total_tokens": 14},
    )


class Model:
    """Scripted ChatModel: records the public request and returns one chunk."""

    def __init__(self, script):
        self.script = script if callable(script) else list(script)
        self.requests = []

    def bind_tools(self, definitions, **kw):
        parent, bound = self, copy.deepcopy(definitions)

        class Bound:
            async def astream(self, messages):
                async for item in parent.generate(messages, bound):
                    yield item

        return Bound()

    async def astream(self, messages):
        async for item in self.generate(messages, []):
            yield item

    async def generate(self, messages, definitions):
        request = {
            "messages": copy.deepcopy(messages),
            "tools": copy.deepcopy(definitions),
            "planner": any(
                getattr(m, "additional_kwargs", {}).get("guidance") == "role:planner"
                for m in messages
            ),
            "task": None,
        }
        for message in messages:
            if isinstance(message.content, str) and message.content.startswith("本次小任务："):
                request["task"] = json.loads(message.content.split("：", 1)[1])
        self.requests.append(request)
        assert len(self.requests) < 40, "scripted fixture failed to converge"
        item = self.script(request) if callable(self.script) else self.script.pop(0)
        if isinstance(item, BaseException):
            raise item
        yield item
