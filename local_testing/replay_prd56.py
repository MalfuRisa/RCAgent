"""Exact archived MCP receipts through the normal product CLI, with scripted models."""

import argparse
import asyncio
import json
import os
from pathlib import Path
from uuid import uuid4

from mcp.types import CallToolResult

from agents.investigation_session import InvestigationSession
from .multiturn_cases import CLIENT, FRONTEND, HISTORY, METRIC, OPERATOR, ROOT, WINDOW, execute_turn, input_for, read, save, stamp
from .prd56_acceptance import ERROR_FOLLOWUP, OPEN_INPUT, score_open, score_peak
from .replay_multiturn import BACKEND, ROUTE, ReplayMcp, model_script as original_script, points
from .run_investigation import run
from .tests.test_core_investigation import ScriptedModel, reply

OPEN_ARCHIVE = ROOT / "var/prd50-intranet/20261125-090645-7bc5427d"
PEAK_ARCHIVE = ROOT / "var/prd53-intranet/20261125-155507-9481f377"
QUERIER = "kylin-insights-querier"
RAW_IDS = {FRONTEND: "source_a332ddf887d8432288d2259e9c64b091",
           OPERATOR: "source_340fd5ef1c284705bb6802aede0309a2",
           QUERIER: "source_bac9017475b648ec8cdf006d51eb20fc"}
FRONT_SINGLE = "source_79812a31bc6b4e5ca92f8e7e4ba23760"
MODEL = "local_testing.replay_prd56"


def receipt(path, sid):
    return read(path / "graph" / "sources" / (sid + ".json"))


def raw_open(server):
    return receipt(OPEN_ARCHIVE / "open-prd50", RAW_IDS[server])


def curve(raw, metric):
    chart = next(chart for chart in raw["structuredContent"]["data"]["charts"] if chart["metricKey"] == metric)
    return {t // 1000: value for t, value in chart["series"][0]["points"] if value is not None}


class Replay(ReplayMcp):
    async def call_tool(self, name, arguments):
        assert name == HISTORY and arguments["client"] == CLIENT and arguments["time"] == WINDOW
        server = arguments["server"]
        if self.scenario == "a1":
            assert server == FRONTEND and arguments["metrics"] == [METRIC]
            raw = receipt(PEAK_ARCHIVE / "turn-1", FRONT_SINGLE)
        else:
            assert self.scenario == "b1", f"unexpected replay MCP call {arguments}"
            raw = raw_open(server)
            got = [chart["metricKey"] for chart in raw["structuredContent"]["data"]["charts"]]
            assert sorted(arguments["metrics"]) == sorted(got)
        return CallToolResult.model_validate(raw)


def material(messages):
    return next(str(m.content) for m in messages if m.additional_kwargs.get("closeout_material"))


def view(messages):
    message = next(m for m in reversed(messages) if m.additional_kwargs.get("evidence_view"))
    return json.loads(str(message.content).split("\n", 1)[-1])


def peak_draft(messages, tools):
    assert not tools
    context = material(messages)
    assert "09:01 达峰" in context and "前一分钟 09:00" in context and "13,297.3 µs" in context
    assert "/points/44" in context and "/points/45" in context
    return reply(next(line[2:].split(" 原文 ")[0] for line in context.splitlines() if "峰前一分钟值" in line))


def dispatch(server):
    return reply(call=(f"dispatch-{server}", "dispatch_business", {
        "question": f"查 {CLIENT} 作为客户端访问 {server} 的普通响应时延与请求率分钟曲线"
                    + ("及客户端错误比例" if server == QUERIER else ""),
        "tools": [HISTORY], "decision_impact": "用同路径分钟对照判断时延异常的解释范围",
        "return_mode": "first_result",
    }))


def worker(server, metrics=None):
    raw = raw_open(server)
    offered = [chart["metricKey"] for chart in raw["structuredContent"]["data"]["charts"]]
    return reply(call=(f"sample-{server}", HISTORY, {
        "client": CLIENT, "server": server, "datasetId": "app-path", "metrics": metrics or offered,
        "time": WINDOW, "chartFormat": "text",
    }))


def close(reason):
    return reply(call=("close-" + reason, "close_investigation", {"reason": "尝试从原文交付现象与剩余问题"}))


def after_deferral(messages, _tools):
    assert any("deferred" in str(m.content) and "client_error_ratio" in str(m.content)
               for m in messages if m.type == "tool")
    checked = view(messages)["investigation_checks"]["checked_comparisons"]
    assert any(item["scope"]["path"] == [CLIENT, FRONTEND] and
               [obs["value"] for obs in item["observations"]] == [6.68333, 0.233333] for item in checked)
    return dispatch(OPERATOR)


def write_open(messages, tools):
    assert not tools
    context = material(messages)
    assert "6.68333 /s" in context and "0.233333 /s" in context
    assert "呈短时尖峰" in context and "持续高位" in context
    return reply(" ".join(line[2:].split(" 原文 ")[0] for line in context.splitlines()
                          if line.startswith("- ") and ("普通响应时延" in line or "根因" in line)))


def followup_draft(messages, _tools):
    pending = view(messages)["investigation_checks"]["pending_checks"]
    assert pending and all(item["scope"]["metric"] != "request_rate" for item in pending)
    assert any(item["scope"]["path"] == [CLIENT, FRONTEND] for item in pending)
    return reply("还需核对异常路径同一分钟的客户端错误比例，原因仍待查证。")


def followup_after_deferral(messages, _tools):
    assert any("收尾前处理" in str(message.content) and "client_error_ratio" in str(message.content)
               for message in messages)
    return close("followup")


def followup_after_second_check(messages, _tools):
    assert any("deferred" in str(m.content) and OPERATOR in str(m.content) for m in messages if m.type == "tool")
    return close("all-checks-surfaced")


def write_followup(messages, tools):
    assert not tools
    text = material(messages)
    assert "客户端错误比例" in text
    return reply("无法确认 frontend 的时延尖峰和错误率发生在同一时刻，仍缺该路径的同分钟错误比例。")


async def child(archive, input_path, scenario):
    scripts = {
        "a1": lambda: original_script("first"),
        "a2": lambda: [peak_draft],
        "b1": lambda: [dispatch(FRONTEND), worker(FRONTEND), close("early"), after_deferral, worker(OPERATOR),
                       dispatch(QUERIER), worker(QUERIER), dispatch(FRONTEND), worker(FRONTEND, ["request_rate"]),
                       close("done"), write_open],
        "b2": lambda: [followup_draft, followup_after_deferral, followup_after_second_check, write_followup],
    }

    def runtime(outputs, **kwargs):
        return InvestigationSession(outputs, model=ScriptedModel(scripts[scenario]()),
            native=Replay(outputs, scenario, kwargs["cancellation"]), **kwargs)
    return await run(archive, input_path, runtime_factory=runtime)


async def suite(root, only=None):
    root.mkdir(parents=True, exist_ok=False)
    earlier = read(OPEN_ARCHIVE / "inputs/open.json")
    assert OPEN_INPUT == earlier
    env = {**os.environ, "RCAGENT_WORKSPACE_ROOT": str(root / "workspace"), "RCAGENT_MCP_PROFILE": "business",
           "RCAGENT_BUSINESS_MCP_URL": ROUTE, "RCAGENT_BUSINESS_BACKEND_URL": BACKEND,
           "RCAGENT_BUSINESS_MCP_TOKEN": "", "RCAGENT_NATIVE_TRACE_REQUESTS": "true", "RCAGENT_MODEL_CONTEXT_TOKENS": "0"}

    async def turn(label, state):
        item = await execute_turn(root / label, state, env, replay=label, replay_module=MODEL)
        print(f"{label} {item['answer_status']}，取数 {item['formal_business_calls']}，CLI {item['cli_seconds']}", flush=True)
        return item

    old = PEAK_ARCHIVE / "turn-2" / "graph"
    baseline = {"draft": (old / "closeout-model.md").read_text(encoding="utf-8"),
                "material": (old / "closeout-material.md").read_text(encoding="utf-8"), "archive": str(old)}
    front = {t//1000: value for t, value in points(receipt(PEAK_ARCHIVE / "turn-1", FRONT_SINGLE))}
    open_curves = {"latency": {server: curve(raw_open(server), METRIC) for server in [FRONTEND, OPERATOR]},
                   "request_rate": curve(raw_open(FRONTEND), "request_rate")}
    save(root / "references.json", {"peak_baseline": baseline, "open_archive": str(OPEN_ARCHIVE), "open_raw_sources": RAW_IDS})
    runs, scores = {}, {}
    if only != "B":
        one = runs["a1"] = await turn("a1", input_for(0))
        two = runs["a2"] = await turn("a2", input_for(1, one["identity"]["incident_id"]))
        scores["A"] = score_peak(one, two, front)
        scores["A"]["old_misinterpretation_preserved"] = "08:59" in baseline["draft"] and "09:01" not in baseline["material"]
    if only != "A":
        opened = runs["b1"] = await turn("b1", OPEN_INPUT)
        follow = runs["b2"] = await turn("b2", {"incident_id": opened["identity"]["incident_id"], "incident_text": ERROR_FOLLOWUP})
        checks = scores["B"] = score_open(opened, open_curves)
        first_events = (root / "b1/graph/events.jsonl").read_text(encoding="utf-8")
        later_events = (root / "b2/graph/events.jsonl").read_text(encoding="utf-8")
        pending = [item for item in follow["investigation_checks"] if item["status"] != "checked"]
        checks.update(no_duplicate_business=opened["formal_business_calls"] == 3 and "historical_query_hit" in first_events,
                      independent_concurrent_rate=any(item["scope"]["path"] == [CLIENT, FRONTEND]
                          and item["scope"]["metric"] == "request_rate" and item["status"] == "checked"
                          and [p["value"] for p in item["observations"]] == [6.68333, 0.233333]
                          and "6.68333 /s" in opened["body"] and "0.233333 /s" in opened["body"]
                          for item in opened["investigation_checks"]),
                      close_tool_deferred="closeout_deferred_for_check" in first_events,
                      direct_text_deferred="closeout_deferred_for_check" in later_events and "direct_text" in later_events,
                      followup_restored=follow["answer_status"] == "completed" and follow["identity"]["turn_seq"] == 2
                         and any(item["scope"]["metric"] == "client_error_ratio" for item in pending)
                         and all(item["scope"]["metric"] != "request_rate" for item in pending),
                      error_ratio_specific_to_its_path=all(item["scope"]["path"] == [CLIENT, QUERIER]
                         for item in opened["investigation_checks"] if item["scope"]["metric"] == "client_error_ratio"
                         and item["status"] == "checked")
                         and any(item["scope"]["metric"] == "client_error_ratio" and item["status"] == "checked"
                         for item in opened["investigation_checks"]))
    passed = all(all(checks.values()) for checks in scores.values())
    save(root / "summary.json", {"mode": "offline_archived_http_mcp_and_scripted_model", "status": "passed" if passed else "failed",
                                "runs": runs, "checks": scores, "finished_at": stamp()})
    print(root, scores, flush=True)
    return passed


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path, nargs="?")
    parser.add_argument("input", type=Path, nargs="?")
    parser.add_argument("--child", choices=("a1", "a2", "b1", "b2"))
    parser.add_argument("--only", choices=("A", "B"))
    args = parser.parse_args()
    if args.child:
        passed = asyncio.run(child(args.archive, args.input, args.child))
    else:
        batch = stamp()[:19].replace("-", "").replace(":", "").replace("T", "-") + "-" + uuid4().hex[:8]
        passed = asyncio.run(suite((args.archive or ROOT / "var/prd56-local" / batch).resolve(), args.only))
    raise SystemExit(0 if passed else 1)
