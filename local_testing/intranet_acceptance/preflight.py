"""Verify real HTTP routes and archive independent values before launching the agent."""

import asyncio
import json
import math
from contextlib import asynccontextmanager
from datetime import datetime
from secrets import token_hex

import httpx
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

from .settings import BEIJING, save_json, stamp, verify_endpoint, verify_model_endpoint


async def probe_model(url, model, key, *, ali_token_plan=False):
    await verify_model_endpoint(url, ali_token_plan=ali_token_plan)
    args = {
        "model": model,
        "messages": [{"role": "user", "content": "Call preflight_echo with value ready. Do not write a reply."}],
        "tools": [{"type": "function", "function": {
            "name": "preflight_echo", "description": "Synthetic connectivity check",
            "parameters": {"type": "object", "properties": {"value": {"type": "string"}}, "required": ["value"]},
        }}],
        "stream": True, "max_tokens": 192, "temperature": 0,
    }
    model_reported = None
    called = {}
    async with asyncio.timeout(75), httpx.AsyncClient(trust_env=False, timeout=65) as client:
        async with client.stream("POST", url.rstrip("/") + "/chat/completions",
                                 headers={"Authorization": f"Bearer {key}"} if key else {}, json=args) as reply:
            reply.raise_for_status()
            async for line in reply.aiter_lines():
                if not line.startswith("data: ") or line[6:] == "[DONE]":
                    continue
                packet = json.loads(line[6:])
                model_reported = packet.get("model") or model_reported
                for choice in packet.get("choices") or ():
                    for call in (choice.get("delta") or {}).get("tool_calls") or ():
                        entry = called.setdefault(call.get("index", 0), {"name": "", "arguments": ""})
                        fn = call.get("function") or {}
                        entry["name"] += fn.get("name") or ""
                        entry["arguments"] += fn.get("arguments") or ""
    for entry in called.values():
        if entry["name"] == "preflight_echo" and json.loads(entry["arguments"]).get("value") == "ready":
            if ali_token_plan and model_reported != model:
                raise ValueError(f"阿里 Token Plan 返回的模型标识不符，收到 {model_reported!r}")
            return {"availability": "ok", "streaming_tool_call": True, "reported_model": model_reported}
    raise ValueError("模型连通，兼容接口没有返回有效的流式工具调用")


@asynccontextmanager
async def mcp_session(url, token):
    headers = {"Authorization": f"Bearer {token}"} if token else {}
    async with streamablehttp_client(url, headers=headers) as (reader, writer, _):
        async with ClientSession(reader, writer) as session:
            init = await session.initialize()
            yield session, init.serverInfo.model_dump()


async def discovery(session, identity, root, kind, expected):
    tools = [item.name for item in (await session.list_tools()).tools]
    save_json(root / f"{kind}-discovery.json", {"identity": identity, "tools": tools})
    if any(identity.get(key) != value for key, value in expected.items()):
        raise ValueError(f"{kind} HTTP MCP 版本不符")
    required = {"insights_query_metrics", "insights_metric_history"} if kind == "business" else {"insights_meta_tag_values"}
    if not required.issubset(tools):
        raise ValueError(f"{kind} HTTP MCP 缺少本批所需工具")


async def probe_controller(url, root):
    parsed = await verify_endpoint(url)
    _, writer = await asyncio.wait_for(
        asyncio.open_connection(parsed.hostname, parsed.port or (443 if parsed.scheme == "https" else 80)), 5,
    )
    writer.close()
    await writer.wait_closed()
    save_json(root / "controller.json", {"tcp": "reachable", "observed_at": stamp(), "url": url})


def querier_request(ref, server, window):
    # The manifest's dataset identifiers are passed as literal equality constraints.
    names = (ref["client"], server)
    if any(not name or any(char in name for char in "'\\\n\r") for name in names):
        raise ValueError("参照查询对象包含非法字符")
    metric = ref["metric"]
    if metric != "server_response_time":
        raise ValueError("本批独立参照只支持普通响应时延")
    expr = "Avg(`rrt`) AS `server_response_time`"
    filters = f"auto_service_0 = '{names[0]}' AND auto_service_1 = '{names[1]}'"
    return {
        "database": "flow_metrics", "table": "application_map", "data_source": "1m",
        "time_start": window["start"], "time_end": window["end"], "interval": 60,
        "sort": {"order_by": "toi", "sorted_by": "DESC"}, "top": 0, "include_history": True,
        "window_size": 1, "fill": "null", "queries": [{
            "query_id": token_hex(8), "where": filters, "select": expr, "args": [],
            "metrics": [expr], "tags": [], "group_by": ["toi"],
        }],
    }


def finite(value):
    return type(value) in (int, float) and math.isfinite(value)


async def querier_reference(root, manifest, window):
    await verify_endpoint(manifest["querier"])
    ref = manifest["reference"]
    headers = {"Client-Version": manifest["client_version"]}
    async with httpx.AsyncClient(base_url=manifest["querier"], headers=headers, timeout=15, trust_env=False) as client:
        async def query(label, server):
            body = querier_request(ref, server, window)
            reply = await client.post("/v3/api/metric", json=body)
            try:
                raw = reply.json()
            except ValueError:
                raw = {"non_json_response": reply.text[:800]}
            save_json(root / f"querier-{label}.json", {"request": body, "status": reply.status_code, "result": raw})
            reply.raise_for_status()
            if str(raw.get("code")) != "200":
                raise ValueError(f"Querier 对 {label} 返回业务状态 {raw.get('code')}")
            rows = raw["data"]["list"]
            if len(rows) != 1:
                raise ValueError(f"{label} 的独立参照缺数据或分组不符")
            metric = ref["metric"]
            samples = [(int(p["toi"]), p[metric]) for p in rows[0].get("history", ()) if finite(p.get(metric))]
            points = dict(samples)
            expected = set(range((window["start"] + 59) // 60 * 60, window["end"] + 1, 60))
            if points.keys() != expected or len(points) != len(samples):
                raise ValueError(f"{label} 历史窗只返回 {len(points)}/{len(expected)} 个可用分钟")
            return label, points

        results = await asyncio.gather(*(query(label, server) for label, server in ref["servers"].items()),
                                       return_exceptions=True)
    failures = [item for item in results if isinstance(item, Exception)]
    if failures:
        raise ExceptionGroup("独立业务原值预检失败", failures)
    return dict(results)


def mcp_series(data, window, ref, server):
    meta = data.get("queryMeta") or {}
    args = meta.get("requested") or {}
    expected = {"auto_service_0": ref["client"], "auto_service_1": server}
    constructed = meta.get("constructed") or {}
    requests = constructed.get("requests") or []
    filters = constructed.get("appliedFilters") or []
    if (
        data.get("time", {}).get("start") != window["start"]
        or data.get("time", {}).get("end") != window["end"]
        or args.get("datasetId") != "app-path" or args.get("time") != window
        or len(filters) != 2 or any(
            item.get("op") != "eq" or item.get("values") != [expected.get(item.get("field"))] for item in filters
        ) or {item.get("field") for item in filters} != set(expected)
        or len(requests) != 1 or requests[0].get("groupBy") != ["toi"] or requests[0].get("interval") != 60
    ):
        return {}
    charts = [chart for chart in data.get("charts") or () if chart.get("metricKey") == ref["metric"]]
    if len(charts) != 1 or charts[0].get("unit") not in {"µs", "μs", "us"} or len(charts[0].get("series") or ()) != 1:
        return {}
    pairs = [(t // 1000, v) for t, v in charts[0]["series"][0]["points"]
             if type(t) is int and t % 60_000 == 0 and finite(v)]
    points = dict(pairs)
    return points if len(points) == len(pairs) else {}


def matching(points, reference):
    if points.keys() != reference.keys():
        return False
    return all(abs(value - reference[t]) <= (
        0.5000001 * 10 ** (math.floor(math.log10(abs(reference[t]))) - 5) if reference[t] else 1e-12
    ) for t, value in points.items())


def scorecard(root, window, reference, points):
    front, op = points["frontend"], points["operator"]
    summary = {}
    for label, curve in points.items():
        at = max(sorted(curve), key=curve.get)
        triplet = [curve.get(at - 60), curve[at], curve.get(at + 60)]
        if None in triplet:
            raise ValueError(f"{label} 窗口最高点缺少前后分钟，固定双路径验收题需要换窗")
        summary[label] = {
            "item": reference["servers"][label], "peak_ts": at,
            "peak_beijing": datetime.fromtimestamp(at, BEIJING).strftime("%H:%M"),
            "triplet_us": triplet, "samples": len(curve), "range_us": [min(curve.values()), max(curve.values())],
        }
    at = summary["frontend"]["peak_ts"]
    before, current = op.get(at - 60), op.get(at)
    if before is None or current is None:
        raise ValueError("参照缺少指定峰值分钟的对照")
    compare = "下降" if current < before else "上升" if current > before else "持平"
    summary["frontend"]["shape"] = "短时尖峰" if max(summary["frontend"]["triplet_us"][::2]) < front[at] / 2 else None
    summary["operator"]["shape"] = "窗内相对 frontend 持续高位" if min(op.values()) > max(front.values()) else None
    save_json(root / "independent-truth.json", {
        "route": "direct Querier HTTP", "client": reference["client"], "window": window,
        "path": {"targets": summary, "operator_at_frontend_peak_us": [before, current], "direction": compare,
                 "scoring": "每条路径峰值分钟、峰前、峰值、峰后、形态各 1 项，另计指定同刻方向，共 11 项"},
        "open": {"hypotheses_supported": [label for label, item in summary.items() if item["shape"]],
                 "root_cause": "unverified", "scoring": "两处关键现象各需路径范围、时点或数值和来源。单列无依据归因。"},
    })
    return all(item["shape"] for item in summary.values())


async def check_http(root, manifest, window, services, points=None):
    async with asyncio.timeout(70):
        async with mcp_session(*services["native"][:2]) as (native, identity):
            await discovery(native, identity, root, "native", manifest["mcp_identity"]["native"])
        async with mcp_session(*services["business"][:2]) as (business, identity):
            await discovery(business, identity, root, "business", manifest["mcp_identity"]["business"])
            if points is None:
                return True
            return await check_business(root, manifest["reference"], window, business, points)


async def check_business(root, ref, window, business, points):
    for label, server in ref["servers"].items():
        args = {"datasetId": "app-path", "client": ref["client"], "server": server, "time": window,
                "metrics": [ref["metric"]]}
        reply = await business.call_tool("insights_metric_history", args)
        raw = reply.structuredContent or {}
        save_json(root / f"mcp-path-{label}.json", {"arguments": args, "isError": reply.isError, "result": raw})
        actual = mcp_series(raw.get("data") or {}, window, ref, server)
        if reply.isError or not matching(actual, points[label]):
            raise ValueError(f"业务 MCP 与独立 Querier 的 {label} 曲线不一致")
        save_json(root / f"match-{label}.json", {"points_compared": len(actual), "unit": "µs", "matched": True})
    args = {"time": window, "chartFormat": "none", "plans": [{
        "datasetId": "app-path", "metrics": [ref["metric"]], "limit": 10,
        "filters": [{"field": "auto_service_0", "op": "eq", "values": [ref["client"]]}],
    }]}
    try:
        async with asyncio.timeout(20):
            reply = await business.call_tool("insights_query_metrics", args)
    except Exception as error:
        save_json(root / "mcp-open-discovery.json", {"arguments": args, "error_type": type(error).__name__})
        return False
    raw = reply.structuredContent or {}
    save_json(root / "mcp-open-discovery.json", {"arguments": args, "isError": reply.isError, "result": raw})
    rows = [row for block in (raw.get("data") or {}).get("results") or () for row in block.get("rows") or ()]
    prefix = f"{ref['client']} → "
    targets = {row["label"][len(prefix):].rsplit(" @", 1)[0] for row in rows
               if str(row.get("label") or "").startswith(prefix)}
    return not reply.isError and set(ref["servers"].values()).issubset(targets)
