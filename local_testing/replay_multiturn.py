"""Run the CLI and real graph in separate processes with archived MCP replies."""

import argparse
import asyncio
import os
import shutil
from pathlib import Path
from uuid import uuid4

from mcp.types import CallToolResult

from agents.investigation_session import InvestigationSession
from platforms.insights_v5.native_session import NativeMcpSession

from .multiturn_cases import (
    CLIENT, FRONTEND, HISTORY, METRIC, OPERATOR, ROOT, SWITCH_WINDOW, WINDOW,
    execute_turn, expected_answers, input_for, read, save, score_main, stamp,
)
from .run_investigation import run
from .tests.test_core_investigation import ScriptedModel, reply


REFERENCE = ROOT / "var/prd50-intranet/20261125-105040-ea417c50/path-prd50/graph"
SOURCE_FILES = {
    FRONTEND: "source_1dc5097139534ff19fd6e7b4a347d408.json",
    OPERATOR: "source_5f34a9b7d6324395accc1096e65d2599.json",
}
LABELS = ("first", "prior", "other", "correction")
ROUTE = "http://archive-replay.example.test/mcp"
BACKEND = "http://archive-reference.example.test"
CONFLICT_VALUE = 220987
NARROW_WINDOW = {"start": 1795481940, "end": 1795482060}
NARROW_PEAK_WINDOW = {"start": 1795481940, "end": 1795482000}
VARIANT_WINDOWS = {"window": SWITCH_WINDOW, "narrow": NARROW_WINDOW, "narrow-peak": NARROW_PEAK_WINDOW}


def archived(server):
    return read(REFERENCE / "sources" / SOURCE_FILES[server])


def points(raw):
    return raw["structuredContent"]["data"]["charts"][0]["series"][0]["points"]


class ReplayMcp(NativeMcpSession):
    def __init__(self, outputs, scenario, cancellation):
        super().__init__(outputs, cancellation=cancellation, profile="business")
        self.scenario = scenario
        self.tools = {entry["function"]["name"]: entry for entry in read(REFERENCE / "runtime.json")["tools"]
                      if entry["function"]["name"] == HISTORY}
        self.source_context = {"family": "business", "mcp_url": ROUTE, "configured_backend": BACKEND,
                               "server_identity": {"serverInfo": {"name": "archived-http-mcp", "version": "1"}}}

    async def __aenter__(self):
        self.client = self
        self.outputs.save("runtime.json", {"profile": "replay_fixture", "source": self.source_context, "remote": False})
        self.outputs.event("replay_transport_initialized", "system", self.source_context)
        return self

    async def __aexit__(self, *_):
        pass

    async def call_tool(self, name, arguments):
        assert name == HISTORY and arguments["client"] == CLIENT and arguments["metrics"] == [METRIC]
        server, window = arguments["server"], arguments["time"]
        assert server == (OPERATOR if self.scenario == "other" else FRONTEND)
        expected = VARIANT_WINDOWS.get(self.scenario, WINDOW)
        assert window == expected
        raw = archived(server)
        if self.scenario == "conflict":
            samples = points(raw)
            peak = max(samples, key=lambda point: point[1])
            peak[1] = CONFLICT_VALUE
            raw["content"] = []
        elif self.scenario in VARIANT_WINDOWS:
            data = raw["structuredContent"]["data"]
            metadata = data["queryMeta"]
            metadata["requested"]["time"] = window
            samples = [] if self.scenario == "window" else [pair for pair in points(raw)
                       if window["start"] * 1000 <= pair[0] <= window["end"] * 1000]
            metadata["coverage"]["returnedRows"] = len(samples)
            data = {"time": window, "queryMeta": metadata, "metrics": [{"key": METRIC, "unit": "µs", "stats": {}}],
                    "charts": [{"metricKey": METRIC, "unit": "µs", "series": [{"points": samples}]}]}
            raw = {"content": [], "isError": False, "structuredContent": {"data": data}}
        return CallToolResult.model_validate(raw)


def evidence_projection(messages):
    import json
    view = next(str(m.content).split("\n", 1)[-1] for m in reversed(messages)
                if m.additional_kwargs.get("evidence_view"))
    return json.loads(view)["incident_context_data"]


def model_script(scenario):
    def synthesize(messages, tools):
        assert not tools
        section = next(str(m.content) for m in messages if m.additional_kwargs.get("closeout_material"))
        # The replay model writes from the exact model-visible material; the
        # reference samples are read separately by the scorer.
        facts = [line[2:].split(" 原文 ", 1)[0] for line in section.splitlines()
                 if line.startswith("- ") and not line.startswith("- 原始曲线入口")]
        return reply(" ".join(facts))

    def compact(messages, tools):
        assert not tools and "压缩旧轮次" in messages[-1].content
        assert "older_deliveries" in messages[-1].content and FRONTEND in messages[-1].content
        return reply("首轮查了 frontend 分钟曲线。对采样完整性的表述仍需由原文逐点核对。用户正在沿用该时段追查有向路径。")

    if scenario in {"prior", "correction"}:
        return [synthesize]
    server = OPERATOR if scenario == "other" else FRONTEND
    window = VARIANT_WINDOWS.get(scenario, WINDOW)

    def choose_task(messages, tools):
        assert "dispatch_business" in [definition["function"]["name"] for definition in tools]
        frame = evidence_projection(messages)
        assert frame["raw_coverage"]["only_query_servers"] == [server], frame
        assert frame["raw_coverage"]["window"] == window, frame
        return reply(call=("dispatch-history", "dispatch_business", {
            "question": f"查 {CLIENT} 作为客户端访问 {server} 的普通响应时延分钟曲线，沿用本轮绝对窗",
            "tools": [HISTORY], "return_mode": "first_result",
        }))

    def query(messages, tools):
        assert HISTORY in [definition["function"]["name"] for definition in tools]
        assert server in str(messages)
        return reply(call=("replay-history", HISTORY, {
            "client": CLIENT, "server": server, "datasetId": "app-path", "metrics": [METRIC], "time": window,
            "chartFormat": "text",
        }))

    def first(messages, tools):
        return choose_task(messages, tools) if tools else synthesize(messages, tools)

    return [*([compact] if scenario == "other" else []), first, query, synthesize]


async def child(output, input_path, scenario):
    def runtime(outputs, **kwargs):
        if scenario in {"retry", "unauthorized"}:
            raise AssertionError("A receipt must not start a runtime")
        native = ReplayMcp(outputs, scenario, kwargs["cancellation"])
        return InvestigationSession(outputs, model=ScriptedModel(model_script(scenario)), native=native, **kwargs)
    return await run(output, input_path, runtime_factory=runtime)


async def suite(root):
    root.mkdir(parents=True, exist_ok=False)
    database = root / "workspace"
    env = {**os.environ, "RCAGENT_WORKSPACE_ROOT": str(database), "RCAGENT_MCP_PROFILE": "business",
           "RCAGENT_BUSINESS_MCP_URL": ROUTE, "RCAGENT_BUSINESS_BACKEND_URL": BACKEND,
           "RCAGENT_BUSINESS_MCP_TOKEN": "", "RCAGENT_NATIVE_TRACE_REQUESTS": "true",
           "RCAGENT_MODEL_CONTEXT_TOKENS": "0", "RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS": "0"}
    expected = expected_answers(*[
        {t // 1000: value for t, value in points(archived(server))} for server in (FRONTEND, OPERATOR)
    ])
    save(root / "reference.json", {"kind": "archived_http_mcp_raw", "origin": str(REFERENCE),
                                  "sources": SOURCE_FILES, "main_answers": expected,
                                  "synthetic_conflict_value": CONFLICT_VALUE})
    runs = []
    incident_id = None
    for index, scenario in enumerate(LABELS):
        turn_env = {**env, "RCAGENT_MODEL_CONTEXT_TOKENS": "1500"} if scenario == "other" else env
        observation = await execute_turn(root / f"turn-{index + 1}", input_for(index, incident_id), turn_env, replay=scenario)
        runs.append(observation)
        incident_id = observation["identity"]["incident_id"]
        print(f"回放第 {index + 1} 轮 {observation['answer_status']} {observation['formal_business_calls']} 次回放取数", flush=True)
        if not incident_id:
            break
    scores = score_main(runs, expected)
    variants = {}
    if len(runs) == 4 and incident_id:
        questions = {
            "window": "改到北京时间2026年11月24日 09:17–10:16，从该客户端到 frontend 查普通响应时延分钟曲线。峰值是哪一分钟，是多少？",
            "conflict": "刷新刚才的那一分钟 frontend 的原值。",
        }
        for label, question in questions.items():
            folder = root / "variants" / label
            branch = folder / "workspace"
            branch.mkdir(parents=True)
            shutil.copyfile(database / "workspace.sqlite3", branch / "workspace.sqlite3")
            variants[label] = await execute_turn(folder / "run", {"incident_id": incident_id, "incident_text": question},
                                                 {**env, "RCAGENT_WORKSPACE_ROOT": str(branch)}, replay=label)
        retry = {**input_for(3, incident_id), "message_id": runs[-1]["identity"]["message_id"]}
        variants["duplicate"] = await execute_turn(root / "variants" / "duplicate", retry, env, replay="retry")
        variants["unauthorized"] = await execute_turn(root / "variants" / "unauthorized", retry, {
            **env, "RCAGENT_WORKSPACE_PRINCIPAL": "other-replay-scope",
        }, replay="unauthorized")
    checks = {}
    if variants:
        compacted, restored = runs[2]["summary_saved"], runs[3]["restored"]
        check_window, check_conflict = variants["window"], variants["conflict"]
        proof = check_conflict["conflicts"]
        first_source = runs[0]["outgoing"][0]["source_id"] if runs[0]["outgoing"] else None
        checks = {
            "compaction_restored_from_new_process": bool(compacted and restored.get("covered_through") == compacted["covered_through"]
                and read(root / "turn-3/process.json")["pid"] != read(root / "turn-4/process.json")["pid"]
                and runs[2]["rounds_by_role"].get("incident_compaction") == 1),
            "new_window_queried_without_old_source": check_window["formal_business_calls"] == 1 and not check_window["raw_reads"]
                and check_window["restored"]["resolved_scope"]["scope"]["query_window"] == SWITCH_WINDOW
                and "缺少" in (check_window["body"] or ""),
            "both_conflicting_originals_delivered": check_conflict["formal_business_calls"] == 1 and bool(proof)
                and len({item["source_id"] for item in proof[0]["observations"]}) == 2
                and first_source in (check_conflict["body"] or "") and "待核对" in (check_conflict["body"] or "")
                and str(CONFLICT_VALUE) in (check_conflict["body"] or "").replace(",", ""),
            "duplicate_returned_archived_body": variants["duplicate"]["delivery_status"] == "duplicate"
                and variants["duplicate"]["identity"] == runs[3]["identity"]
                and variants["duplicate"]["body"] == runs[3]["body"] and not variants["duplicate"]["model_rounds_sent"],
            "other_scope_denied": "没有读取权限" in (variants["unauthorized"]["body"] or "")
                and not variants["unauthorized"]["model_rounds_sent"],
        }
    passed = len(scores) == 4 and all(entry["passed"] for entry in scores) and bool(checks) and all(checks.values())
    save(root / "summary.json", {"mode": "offline_replayed_http_sources_and_scripted_model", "status": "passed" if passed else "failed",
                                "finished_at": stamp(), "runs": runs, "scores": scores, "variant_checks": checks, "variants": variants})
    print(f"回放归档 {root}", flush=True)
    return passed


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path, nargs="?")
    parser.add_argument("input", type=Path, nargs="?")
    parser.add_argument("--child", choices=[*LABELS, *VARIANT_WINDOWS, "conflict", "retry", "unauthorized"])
    args = parser.parse_args()
    if args.child:
        passed = asyncio.run(child(args.output, args.input, args.child))
    else:
        batch = stamp()[:19].replace("-", "").replace(":", "").replace("T", "-") + "-" + uuid4().hex[:8]
        passed = asyncio.run(suite((args.output or ROOT / "var/prd53-local" / batch).resolve()))
    raise SystemExit(0 if passed else 1)
