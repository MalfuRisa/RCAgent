"""PRD46 local replay harness: product graph with archived tool responses.

The model and MCP transport are injected; tool payloads come from a prior
``product-graph/sources.json`` and ``sources/``.  A missing match is returned
as an explicit replay error, never as a fabricated success.
"""

import asyncio
import copy
import json
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from platforms.business_policy import BUSINESS_READS
from platforms.insights_v5.diagnostic_policy import NATIVE_READS
from platforms.insights_v5.native_session import NativeMcpSession

from .prd46_fixtures import BUSINESS_DEFS, NATIVE_DEFS, Model, chunk


REPO = Path(__file__).resolve().parents[1]
ARCHIVE = REPO / "学习材料归档/04-Agent学习/改动优化/证据就绪收尾与精简成稿-2026-11-19"
PRIOR = REPO / "学习材料归档/04-Agent学习/改动优化/取数交接与主动成稿-2026-11-18"
SIMPLE_GRAPH = PRIOR / "simple-direct-r3/product-graph"
R6_GRAPH = PRIOR / "investigation-r6/product-graph"
SIMPLE_INPUT = SIMPLE_GRAPH / "input.json"
R6_INPUT = R6_GRAPH / "input.json"

REPLAY_TOOL_DEFS = {
    name: {
        "type": "function",
        "function": {
            "name": name,
            "description": "Local replay of an archived business response.",
            "parameters": {
                "type": "object",
                "additionalProperties": True,
                "properties": {},
            },
        },
    }
    for name in ("insights_list_paths", "insights_find_anomalies")
}


def load_replay_sources(graph_dir):
    manifest = json.loads((graph_dir / "sources.json").read_text(encoding="utf-8"))
    sources = []
    for item in manifest:
        path = graph_dir / "sources" / (item["source_id"] + ".json")
        raw = json.loads(path.read_text(encoding="utf-8"))
        sources.append({**item, "raw": raw, "used": False})
    return sources


def _time(args):
    value = args.get("time") or {}
    return value.get("start"), value.get("end")


def _filters(values):
    found = []
    for item in values or []:
        found.append(
            (
                item.get("field"),
                item.get("op"),
                tuple(item.get("values") or ()),
            )
        )
    return tuple(sorted(found))


def _metrics(values):
    return set(values or ())


def _plans(args):
    return args.get("plans") or []


class ReplayNative(NativeMcpSession):
    """One integrated fake whose tool results are the archived originals."""

    def __init__(self, outputs, sources, **kw):
        super().__init__(outputs, **kw)
        self.tools = copy.deepcopy({**NATIVE_DEFS, **BUSINESS_DEFS, **REPLAY_TOOL_DEFS})
        self.profile = "integrated"
        self.allowed = BUSINESS_READS | NATIVE_READS
        self.availability = {family: {"status": "available"} for family in ("business", "native")}
        self.routes = {name: "business" if name in BUSINESS_READS else "native" for name in self.tools}
        self.client = self
        self.sent = []
        self.replay_sources = sources
        self.no_match = []
        self.source_context = {
            "family": "business",
            "mcp_url": "replay://local",
            "configured_backend": "replay-archive",
            "server_identity": {
                "serverInfo": {"name": "replay", "version": "local"}
            },
        }

    async def __aenter__(self):
        return self

    async def __aexit__(self, *args):
        pass

    def _match_query_metrics(self, source, args):
        if source["tool_name"] != "insights_query_metrics":
            return False
        baseline = source.get("arguments") or {}
        requested = _plans(args)
        original = _plans(baseline)
        if len(requested) != len(original):
            return False
        for left, right in zip(requested, original):
            if left.get("datasetId") != right.get("datasetId"):
                return False
            if _filters(left.get("filters")) != _filters(right.get("filters")):
                return False
            if not _metrics(left.get("metrics")) <= _metrics(right.get("metrics")):
                return False
        return _time(args) == _time(baseline)

    def _match_metric_history(self, source, args):
        if source["tool_name"] != "insights_metric_history":
            return False
        baseline = source.get("arguments") or {}
        for key in ("datasetId", "client", "server"):
            if args.get(key) != baseline.get(key):
                return False
        if not _metrics(args.get("metrics")) <= _metrics(baseline.get("metrics")):
            return False
        return _time(args) == _time(baseline)

    def _match_list_paths(self, source, args):
        if source["tool_name"] != "insights_list_paths":
            return False
        baseline = source.get("arguments") or {}
        if args.get("datasetId") != baseline.get("datasetId"):
            return False
        if _filters(args.get("filters")) != _filters(baseline.get("filters")):
            return False
        if int(args.get("limit") or 0) != int(baseline.get("limit") or 0):
            return False
        return _time(args) == _time(baseline)

    def _match_anomalies(self, source, args):
        if source["tool_name"] != "insights_find_anomalies":
            return False
        baseline = source.get("arguments") or {}
        if tuple(args.get("datasets") or ()) != tuple(baseline.get("datasets") or ()):
            return False
        if _filters(args.get("filters")) != _filters(baseline.get("filters")):
            return False
        return _time(args) == _time(baseline)

    def _match_catalog(self, source, args):
        return (
            source["tool_name"] == "insights_catalog"
            and args.get("datasetId") == (source.get("arguments") or {}).get("datasetId")
        )

    def _matches(self, source, name, args):
        match = {
            "insights_query_metrics": self._match_query_metrics,
            "insights_metric_history": self._match_metric_history,
            "insights_list_paths": self._match_list_paths,
            "insights_find_anomalies": self._match_anomalies,
            "insights_catalog": self._match_catalog,
        }.get(name)
        return bool(match and match(source, args))

    async def call_tool(self, name, args):
        self.sent.append((name, copy.deepcopy(args)))
        for source in self.replay_sources:
            if source["used"] or not self._matches(source, name, args):
                continue
            source["used"] = True
            raw = source["raw"]
            return SimpleNamespace(
                isError=bool(raw.get("isError", False)),
                model_dump=lambda **kw: copy.deepcopy(raw),
            )
        self.no_match.append({"tool": name, "arguments": copy.deepcopy(args)})
        raw = {
            "isError": True,
            "structuredContent": {
                "data": {},
                "replay": {
                    "matched": False,
                    "tool": name,
                    "arguments": args,
                    "reason": "no archived response matched this tool/window/dataset/direction/metrics call",
                },
            },
        }
        return SimpleNamespace(
            isError=True, model_dump=lambda **kw: copy.deepcopy(raw)
        )


def simple_script():
    direct = {
        "question": "取该客户端在窗口内的响应时延和请求率",
        "object": "k8s-10-44-56-107",
        "metrics": [
            "server_response_time",
            "percentile95",
            "percentile99",
            "request_rate",
        ],
        "dataset_id": "app-path",
        "limit": 10,
        "chart_format": "auto",
    }

    def script(request):
        if request["planner"]:
            if not request["tools"]:
                return chunk(
                    "k8s-10-44-56-107 在该窗口内对外访问的响应时延 last 约为 "
                    "0.24–150.8 ms，请求率约为 0.03–0.47 次/秒。"
                )
            return chunk(calls=[("direct", "query_business_metrics", direct)])
        raise AssertionError("simple replay must not start a Worker")

    return script


R6_DIRECT = {
    "question": "取该客户端在窗口内的响应时延、P95/P99 和请求率",
    "object": "k8s-10-44-56-107",
    "metrics": [
        "server_response_time",
        "percentile95",
        "percentile99",
        "request_rate",
    ],
    "dataset_id": "app-path",
    "limit": 10,
    "chart_format": "auto",
}
R6_PATHS = {
    "datasetId": "network-path",
    "time": {
        "start": 1794793620,
        "end": 1794797220,
        "tzOffsetMinutes": 480,
    },
    "filters": [
        {
            "field": "auto_service_0",
            "op": "eq",
            "values": ["k8s-10-44-56-107"],
        }
    ],
    "scopePolicy": "require-target",
    "limit": 50,
}
R6_HISTORY = {
    "frontend": {
        "datasetId": "app-path",
        "client": "k8s-10-44-56-107",
        "server": "frontend",
        "metrics": ["server_response_time", "percentile95", "percentile99"],
        "time": {
            "start": 1794793620,
            "end": 1794797220,
            "tzOffsetMinutes": 480,
        },
        "chartFormat": "text",
    },
    "clickhouse": {
        "datasetId": "app-path",
        "client": "k8s-10-44-56-107",
        "server": "clickhouse-operator-altinity-clickhouse-operator-metrics",
        "metrics": ["server_response_time"],
        "time": {
            "start": 1794793620,
            "end": 1794797220,
            "tzOffsetMinutes": 480,
        },
        "chartFormat": "text",
    },
    "querier": {
        "datasetId": "app-path",
        "client": "k8s-10-44-56-107",
        "server": "kylin-insights-querier",
        "metrics": ["server_response_time", "percentile95"],
        "time": {
            "start": 1794793620,
            "end": 1794797220,
            "tzOffsetMinutes": 480,
        },
        "chartFormat": "text",
    },
    "10.244": {
        "datasetId": "app-path",
        "client": "k8s-10-44-56-107",
        "server": "10.244.34.224",
        "metrics": ["server_response_time"],
        "time": {
            "start": 1794793620,
            "end": 1794797220,
            "tzOffsetMinutes": 480,
        },
        "chartFormat": "text",
    },
}
R6_LEAD = (
    "frontend 在 10:46 出现单分钟尖峰，clickhouse-operator 路径在窗内持续偏高；"
    "现有可比较样本不足以支持多条路径同刻等幅变慢。"
)
MISSING_LEAD = (
    "现有窗口汇总只能说明已返回路径的时延量级；分钟时序未取得，"
    "无法判断尖峰、持续性或同刻变化。"
)


def investigation_script(with_minutes=True):
    counter = {"planner": 0, "history": 0}

    def script(request):
        if request["planner"]:
            if not request["tools"]:
                return chunk(R6_LEAD if with_minutes else MISSING_LEAD)
            counter["planner"] += 1
            if counter["planner"] == 1:
                return chunk(calls=[("direct", "query_business_metrics", R6_DIRECT)])
            if counter["planner"] == 2:
                return chunk(
                    calls=[
                        (
                            "paths",
                            "dispatch_business",
                            {
                                "question": "列出 network-path 已观察路径",
                                "tools": ["insights_list_paths"],
                            },
                        )
                    ]
                )
            if with_minutes and counter["planner"] == 3:
                return chunk(
                    calls=[
                        (
                            "history",
                            "dispatch_business",
                            {
                                "question": "取四条已观察路径的分钟时序",
                                "tools": ["insights_metric_history"],
                            },
                        )
                    ]
                )
            if with_minutes:
                return chunk(calls=[("close", "close_investigation", {
                    "reason": "已核对现象和对照原值，路径归属仍待查",
                })])
            return chunk(MISSING_LEAD)
        task = request["task"] or {}
        tools = set(task.get("effective_tools") or [])
        if "insights_list_paths" in tools:
            return chunk(calls=[("paths", "insights_list_paths", R6_PATHS)])
        if with_minutes and "insights_metric_history" in tools:
            counter["history"] += 1
            return chunk(
                calls=[
                    (name, "insights_metric_history", args)
                    for name, args in R6_HISTORY.items()
                ]
            )
        return chunk("阶段")

    return script


def _session_factory(sources, model, holder):
    from agents.investigation_session import InvestigationSession

    def factory(out, **kw):
        native = ReplayNative(
            out,
            sources,
            cancellation=kw.get("cancellation"),
            deadline=kw.get("deadline"),
        )
        holder.append(native)
        return InvestigationSession(out, model=model, native=native, **kw)

    return factory


def replay_case(
    name, input_path, graph_dir, script, *, deadline=None,
    sources=None, baseline=None,
):
    from config import settings
    from graph import build_parent_graph

    state = json.loads(Path(input_path).read_text(encoding="utf-8"))
    graph_dir = Path(graph_dir)
    graph_dir.parent.mkdir(parents=True, exist_ok=True)
    if graph_dir.exists():
        raise FileExistsError("Use a new replay directory; earlier runs are retained")
    source_set = (
        sources if sources is not None else load_replay_sources(baseline)
    )
    state["output_directory"] = str(graph_dir.resolve())
    if deadline is not None:
        state["deadline"] = deadline
    model = Model(script)
    holder = []
    database_root = (graph_dir.parent / "workspace").resolve()
    with patch.object(settings, "NATIVE_TRACE_REQUESTS", True), patch.object(
        settings, "WORKSPACE_ROOT", database_root
    ):
        result = asyncio.run(
            build_parent_graph(
                runtime_factory=_session_factory(source_set, model, holder)
            ).ainvoke(state)
        )
    no_match = holder[0].no_match if holder else []
    config = {
        "case": name,
        "input": str(input_path),
        "baseline_sources": (
            str(Path(baseline) / "sources.json") if baseline else "injected"
        ),
        "model": "scripted local model",
        "tools": "archived replay; injected transport",
        "deadline": deadline,
        "requests": len(model.requests),
        "no_match": no_match,
    }
    (graph_dir.parent / "replay-config.json").write_text(
        json.dumps(config, ensure_ascii=False, indent=2), encoding="utf-8"
    )
    return result


def archive_simple(name="simple-direct"):
    graph = ARCHIVE / name / "graph"
    return replay_case(
        name,
        SIMPLE_INPUT,
        graph,
        simple_script(),
        sources=load_replay_sources(SIMPLE_GRAPH),
        baseline=SIMPLE_GRAPH,
    )


def archive_investigation(name="investigation", *, with_minutes=True, deadline=None):
    graph = ARCHIVE / name / "graph"
    return replay_case(
        name,
        R6_INPUT,
        graph,
        investigation_script(with_minutes),
        deadline=deadline,
        sources=load_replay_sources(R6_GRAPH),
        baseline=R6_GRAPH,
    )


def main():
    import time

    ARCHIVE.mkdir(parents=True, exist_ok=True)
    runs = [
        ("simple-direct", lambda: archive_simple()),
        ("investigation", lambda: archive_investigation()),
        (
            "investigation-missing-minute",
            lambda: archive_investigation(
                "investigation-missing-minute",
                with_minutes=False,
                deadline=time.time() + 15.0,
            ),
        ),
    ]
    summary = {}
    for name, run in runs:
        result = run()
        report = result.get("final_report") or {}
        summary[name] = {
            "execution_status": report.get("execution_status"),
            "answer_source": report.get("answer_source"),
            "review_status": report.get("review_status"),
            "stop_reason": report.get("stop_reason"),
            "elapsed_seconds": report.get("elapsed_seconds"),
            "execution_counts": report.get("execution_counts"),
            "body": report.get("body"),
        }
    (ARCHIVE / "summary.json").write_text(
        json.dumps(summary, ensure_ascii=False, indent=2), encoding="utf-8"
    )
    print(json.dumps(summary, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
