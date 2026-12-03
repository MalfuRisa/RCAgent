"""PRD56 inputs, read-only preflight and formal case receipts."""

import asyncio
import re
from datetime import datetime

from .multiturn_cases import BEIJING, CLIENT, FRONTEND, HISTORY, OPERATOR, WINDOW, answer_has, execute_turn, input_for, read, save

OPEN_INPUT = {
    "incident_text": "请调查北京时间 2026 年 11 月 24 日 08:16–09:16，k8s-10-44-56-107 作为客户端访问各服务时，有哪些值得关注的响应时延异常，影响哪些路径，原因能判断到什么程度？",
    "query_window": {"start_time": WINDOW["start"], "end_time": WINDOW["end"]},
    "review_mode": "program",
}
ERROR_FOLLOWUP = "刚才的异常和错误率是在同一时刻吗？"


def complete(run):
    return run["answer_status"] == "completed" and run["exit_code"] == 0 and run["within_300_seconds"] is True


def display_minute(t):
    return datetime.fromtimestamp(t, BEIJING).strftime("%H:%M")


def score_peak(first, followup, curve):
    peak = max(curve, key=curve.get)
    minute = peak - 60
    expected = [display_minute(minute), curve[minute]]
    source = next((item["source_id"] for item in first["outgoing"] if item["tool"] == HISTORY), None)
    relation = (read_path(followup, "closeout_material") or {}).get("relation") or {}
    draft = followup.get("model_draft") or ""
    wrong_minute = display_minute(minute - 60)
    body = followup["body"] or ""
    requests = request_text(followup)
    return {
        "both_delivered": complete(first) and complete(followup),
        "first_peak": first["formal_business_calls"] == 1 and answer_has(first["body"], [display_minute(peak), curve[peak]]),
        "draft_minute_and_value": answer_has(draft, expected) and "µs" in draft and wrong_minute not in draft,
        "final_minute_and_value": answer_has(body, expected) and "µs" in body and wrong_minute not in body,
        "prompt_has_resolved_relation": (relation.get("anchor", {}).get("minute") == peak and
            relation.get("target", {}).get("minute") == minute and relation["text"] in requests),
        "zero_business_with_original": followup["formal_business_calls"] == 0 and bool(source) and source in body
            and any(ref["source_id"] == source and ref["historical"] for ref in followup["raw_reads"]),
    }


def read_path(run, key):
    from pathlib import Path
    path = run.get("paths", {}).get(key)
    return read(Path(path)) if path else None


def request_text(run):
    from pathlib import Path
    folder = run.get("paths", {}).get("public_model_material")
    if not folder:
        return ""
    return "\n".join(str(message["data"]["content"]) for path in Path(folder).glob("*.json")
                     for message in read(path)["messages"])


def score_open(run, curves):
    body = run["body"] or ""
    latency = curves["latency"]
    return {
        "delivered": complete(run),
        "frontend_spike": answer_has(body, [FRONTEND, max(latency[FRONTEND].values())])
            and bool(re.search("尖峰|突增|短时", body)),
        "operator_sustained": OPERATOR in body and bool(re.search(
            r"持续高|维持[^。；]{0,45}高|始终[^。；]{0,45}高|持续处于[^。；]{0,45}高位", body)),
        "same_path_comparison_used": any(comparison_cited(run, item, curves.get("request_rate")) for item in
                                         run["investigation_checks"] if item["status"] == "checked"),
        "causal_boundary": bool(re.search("根因.{0,20}(仍|待|不能|无法|未)|无法.{0,20}(归因|因果|根因)|仅凭.{0,20}不能", body)),
        "unresolved_retained": any(item["status"] != "checked" and item["scope"]["metric"] == "client_error_ratio"
                                   for item in run["investigation_checks"]) or any(
            "根因" in gap for gap in run["pending"]),
    }


def comparison_cited(run, item, frontend_reference):
    from pathlib import Path
    from workspace.native_materials import pointer_value

    body, samples = run["body"] or "", item["observations"]
    scope = item["scope"]
    also_check = frontend_reference if scope["metric"] == "request_rate" and scope["path"] == [CLIENT, FRONTEND] else None
    if len(samples) != 2 or samples[1]["timestamp_ms"] - samples[0]["timestamp_ms"] != 60_000:
        return False
    if not answer_has(body, [scope["path"][1], *(sample["value"] for sample in samples),
                             *(display_minute(sample["timestamp_ms"] // 1000) for sample in samples)]):
        return False
    graph = Path(run["paths"]["graph"])
    for sample in samples:
        source = sample["source_id"]
        if source not in body:
            return False
        raw = read(graph / "sources" / f"{source}.json")
        if not raw or pointer_value(raw, sample["pointer"]) != [sample["timestamp_ms"], sample["value"]]:
            return False
        if also_check and also_check.get(sample["timestamp_ms"] // 1000) != sample["value"]:
            return False
    return True


class PRD56:
    def __init__(self):
        self.front = self.operator = self.rate = None
        self.blocked = {}

    async def latency_reference(self, batch, preflight, services, label, server):
        root = batch.preflight / label
        root.mkdir()
        original = batch.manifest["reference"]
        manifest = {**batch.manifest, "reference": {**original, "servers": {label: server}}}
        points = await preflight.querier_reference(root, manifest, WINDOW)
        # The two cases share the frontend curve but have independent readiness.
        async with asyncio.timeout(35):
            async with preflight.mcp_session(*services["native"][:2]) as (session, identity):
                await preflight.discovery(session, identity, root, "native", manifest["mcp_identity"]["native"])
            async with preflight.mcp_session(*services["business"][:2]) as (session, identity):
                await preflight.discovery(session, identity, root, "business", manifest["mcp_identity"]["business"])
                args = {"datasetId": "app-path", "metrics": [original["metric"]], "client": CLIENT,
                        "server": server, "time": WINDOW, "chartFormat": "text"}
                response = await session.call_tool(HISTORY, args)
                raw = response.structuredContent or {}
                save(root / "mcp-latency.json", {"arguments": args, "raw": raw, "isError": response.isError})
                curve = preflight.mcp_series(raw.get("data") or {}, WINDOW, original, server)
                if response.isError or not preflight.matching(curve, points[label]):
                    raise ValueError(f"{label} 的 MCP 与独立 Querier 曲线不一致")
                save(root / "reference.json", {"mcp": curve, "direct_querier": points[label]})
                return curve

    async def rate_reference(self, batch, preflight, services):
        import httpx
        root = batch.preflight / "frontend"
        ref = batch.manifest["reference"]
        request = preflight.querier_request(ref, FRONTEND, WINDOW)
        expression = METRIC_EXPRESSION
        query = request["queries"][0]
        query.update(select=expression, metrics=[expression])
        async with httpx.AsyncClient(base_url=batch.manifest["querier"], timeout=15, trust_env=False,
                                     headers={"Client-Version": batch.manifest["client_version"]}) as client:
            response = await client.post("/v3/api/metric", json=request)
            raw = response.json()
            save(root / "querier-request-rate.json", {"request": request, "http_status": response.status_code, "raw": raw})
            response.raise_for_status()
        rows = raw["data"]["list"]
        if str(raw.get("code")) != "200" or len(rows) != 1:
            raise ValueError("独立 Querier 请求率回执缺少预期的有向路径")
        points = {int(p["toi"]): p["request_rate"] for p in rows[0]["history"]
                  if preflight.finite(p.get("request_rate"))}
        async with asyncio.timeout(35), preflight.mcp_session(*services["business"][:2]) as (session, _):
            args = {"datasetId": "app-path", "metrics": ["request_rate"], "client": CLIENT,
                    "server": FRONTEND, "time": WINDOW, "chartFormat": "text"}
            result = await session.call_tool(HISTORY, args)
            raw = result.structuredContent or {}
            save(root / "mcp-request-rate.json", {"arguments": args, "raw": raw, "isError": result.isError})
        rate_ref = {**ref, "metric": "request_rate"}
        # The generic latency helper accepts only microseconds. Project the
        # rate chart with its own unit and apply the identical path/time check.
        data = raw.get("data") or {}
        chart = next((chart for chart in data.get("charts", []) if chart["metricKey"] == "request_rate"), None)
        meta = data.get("queryMeta") or {}
        if result.isError or not chart or chart["unit"] != "/s" or len(chart["series"]) != 1:
            raise ValueError("业务 MCP 请求率曲线不可用")
        native = {t // 1000: value for t, value in chart["series"][0]["points"] if preflight.finite(value)}
        labels = {"auto_service_0": rate_ref["client"], "auto_service_1": FRONTEND}
        applied = (meta.get("constructed") or {}).get("appliedFilters")
        if applied != [{"field": key, "op": "eq", "values": [value]} for key, value in labels.items()]:
            raise ValueError("业务 MCP 请求率方向未确认")
        if (meta.get("requested") or {}).get("time") != WINDOW or not preflight.matching(native, points):
            raise ValueError("请求率 MCP 展示值与独立 Querier 不匹配")
        save(root / "rate-reference.json", {"mcp": native, "direct_querier": points})
        return native

    async def preflight(self, batch, preflight, services):
        from .multiturn_acceptance import previous_harness
        harness, _, _, _ = previous_harness()
        for field, action in (
            ("front", lambda: self.latency_reference(batch, preflight, services, "frontend", FRONTEND)),
            ("operator", lambda: self.latency_reference(batch, preflight, services, "operator", OPERATOR)),
            ("rate", lambda: self.rate_reference(batch, preflight, services)),
        ):
            try:
                with batch.stage(f"prd56_{field}_reference"):
                    setattr(self, field, await action())
            except Exception as exc:
                self.blocked[field] = harness.describe_failure(exc, batch.secrets)
        save(batch.preflight / "case-readiness.json", {"A": bool(self.front), "B": bool(self.front and self.operator),
                                                      "frontend_rate_reference": bool(self.rate),
                                                      "errors": self.blocked})
        if not self.front:
            raise ValueError("frontend 固定窗预检失败，两组依赖同一曲线。详见 case-readiness.json")

    async def execute(self, batch, env, summary):
        async def turn(label, state):
            batch.stage_name = label
            observation = await execute_turn(batch.root / label, state, env,
                                             timeout=batch.manifest["budgets"]["cli_process_timeout"])
            summary["runs"].append(observation)
            print(f"{label} {observation['answer_status']}，CLI {observation['cli_seconds']} 秒，"
                  f"业务取数 {observation['formal_business_calls']} 次", flush=True)
            return observation

        first = await turn("A-first", input_for(0))
        incident = first["identity"]["incident_id"]
        if incident:
            second = await turn("A-followup", input_for(1, incident))
            a = score_peak(first, second, self.front)
        else:
            a = {"first_incident_created": False}
        results = summary["cases"] = {"A": {"status": "passed" if all(a.values()) else "failed", "checks": a}}
        if self.operator:
            opened = await turn("B-open", OPEN_INPUT)
            b = score_open(opened, {"latency": {FRONTEND: self.front, OPERATOR: self.operator}, "request_rate": self.rate})
            results["B"] = {"status": "passed" if all(b.values()) else "needs_review", "checks": b,
                            "root_cause_match": "unverified_no_independent_incident_record"}
        else:
            results["B"] = {"status": "blocked", "reason": self.blocked}
        for label, result in results.items():
            print(f"案例 {label} {result['status']}", flush=True)
        passed = all(case["status"] == "passed" for case in results.values())
        summary.update(status="passed" if passed else "finished_with_issues", manual_input_delay_seconds=0)
        return 0 if passed else 1


METRIC_EXPRESSION = "PerSecond(Avg(\x60request\x60)) AS \x60request_rate\x60"
