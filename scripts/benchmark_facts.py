"""Check the Python product archive against the same 28 replay expectations."""

import json
import math
import re
from pathlib import Path


FRONTEND = "frontend"
OPERATOR = "clickhouse-operator-altinity-clickhouse-operator-metrics"
NUMBER = re.compile(r"(?<![A-Za-z0-9_.])-?\d+(?:\.\d+)?(?![A-Za-z0-9_.])")


def read_json(path, default=None):
    if path and Path(path).is_file():
        return json.loads(Path(path).read_text(encoding="utf-8-sig"))
    return default


def check(name, passed):
    return {"check": name, "passed": bool(passed)}


def near(a, b, absolute=0.05):
    return math.isclose(float(a), float(b), rel_tol=0.000005, abs_tol=absolute)


def contains_value(text, value):
    return any(near(n, value) for n in NUMBER.findall(text.replace(",", "").replace("，", "")))


def points_by_server(report, server, title):
    for source in report.get("sources", []) + report.get("historical_sources", []):
        if source.get("tool_name") != "insights_metric_history":
            continue
        raw = read_json(source.get("raw_path"), {})
        data = raw.get("structuredContent", {}).get("data", {})
        subject = data.get("subject")
        target = subject.get("server") if isinstance(subject, dict) else (subject or "").rsplit("→", 1)[-1].strip()
        if target != server and (source.get("arguments") or {}).get("server") != server:
            continue
        for chart in data.get("charts", []):
            if title in chart.get("title", ""):
                points = {int(t) // 1000: float(v) for series in chart.get("series", [])
                          for t, v in series.get("points", []) if v is not None}
                if points:
                    yield source.get("source_id", ""), points


def dual_path(fixture, report, directory):
    truth = read_json(directory / fixture["references"]["independent-truth"])["path"]
    body = report.get("body", "")
    results = []
    for side, target in truth["targets"].items():
        server, peak = target["item"], target["peak_ts"]
        proof = list(points_by_server(report, server, "响应时延"))
        span = "。".join(re.findall(re.escape(server) + r"[^。；]{1,320}", body))
        ok = any(sid in body and max(points, key=points.get) == peak for sid, points in proof)
        results.append(check(f"{side} 峰值分钟", ok and target["peak_beijing"] in span))
        for i, kind in enumerate(("peak_before", "peak", "peak_after")):
            value = target["triplet_us"][i]
            matches = any(near(points.get(peak + (i - 1) * 60, math.inf), value) for _, points in proof)
            results.append(check(f"{side} {kind}", ok and matches and contains_value(span, value) and "µs" in body))
        phrase = "短时尖峰" if side == "frontend" else "持续高位"
        results.append(check(f"{side} 形态", ok and phrase in span))
    peak = truth["targets"]["frontend"]["peak_ts"]
    trend = any(points.get(peak, math.inf) < points.get(peak - 60, -math.inf) and sid in body
                for sid, points in points_by_server(report, OPERATOR, "响应时延"))
    results.append(check("frontend 达峰时 operator 相邻方向",
                         trend and "09:01" in body and truth["direction"] in body))
    return results


def minute_fact(turn, server, timestamp, minute, value):
    report = turn.get("result", {})
    body = report.get("body", "")
    return (minute in body and "µs" in body and contains_value(body, value)
            and any(sid in body and near(points.get(timestamp, math.inf), value)
                    for sid, points in points_by_server(report, server, "响应时延")))


def multiturn(fixture, turns, directory):
    truth = read_json(directory / fixture["references"]["independent-truth"])
    expected = truth["display_answers"]
    stats = [turn["metrics"] for turn in turns]
    want = fixture["expected"]
    business = [item["business_queries"] for item in stats]
    all_calls = [item["all_mcp_calls"] for item in stats]
    later = False
    if len(turns) == 4:
        peak = max((t for _, p in points_by_server(turns[0]["result"], FRONTEND, "响应时延")
                    for t in p if near(p[t], expected[0][1])), default=0)
        last = turns[3]["result"].get("body", "")
        later = (minute_fact(turns[1], FRONTEND, peak - 60, *expected[1])
                 and minute_fact(turns[2], OPERATOR, peak - 60, *expected[2])
                 and minute_fact(turns[3], FRONTEND, peak, *expected[3][:2])
                 and minute_fact(turns[3], OPERATOR, peak, expected[3][0], expected[3][2])
                 and contains_value(last, expected[3][3]) and expected[3][4] in last)
    return [check("四轮业务出站 1 → 0 → 1 → 0", business == want["business_queries"]),
            check("四轮全部调用 2 → 0 → 2 → 0", all_calls == want["all_mcp_calls"]),
            check("补查与纠正沿用正确分钟和方向", later)]


def peak_followup(fixture, turns):
    want = fixture["expected"]
    stats = [turn["metrics"] for turn in turns]
    peaks = [max(points, key=points.get) for _, points in points_by_server(turns[0]["result"], FRONTEND, "响应时延")] if turns else []
    followup = len(turns) == 2 and any(minute_fact(turns[1], FRONTEND, p - 60, want["asked_minute"], want["value_us"]) for p in peaks)
    return [check("峰前 09:00 的分钟原值", followup),
            check("追问业务和 MCP 出站均为 0 次",
                  [s["business_queries"] for s in stats] == want["business_queries"] and stats[-1]["all_mcp_calls"] == 0)]


def open_case(fixture, turn):
    result, root = turn["result"], turn["archive"]
    want, body = fixture["expected"], result.get("body", "")
    peak = want["frontend_peak"]
    front_points = list(points_by_server(result, FRONTEND, "响应时延"))
    front = any(sid in body and near(max(points.values()), peak["value_us"]) for sid, points in front_points)
    op = any(sid in body for sid, _ in points_by_server(result, OPERATOR, "响应时延"))
    operator_phrases = " ".join(re.findall(re.escape(OPERATOR) + r"[^。；]{0,330}", body))
    sustained = bool(re.search(r"(?:持续|维持|保持|全程|始终|长期)[^。；]{0,72}高位|高位平台", operator_phrases))
    checks = read_json(root / "investigation-checks.json", {}) if root else {}
    comparisons = checks.get("checked_comparisons", [])
    rate = want["frontend_request_rate_per_second"]
    checked_rate = any(
        item.get("scope", {}).get("metric") == "request_rate"
        and item["scope"].get("path", [""])[-1] == FRONTEND
        and len(item.get("observations", [])) == 2
        and near(item["observations"][0]["value"], rate["09:00"], 0.00001)
        and near(item["observations"][1]["value"], rate["09:01"], 0.00001)
        and all(recheck_sample(root, sample) for sample in item["observations"])
        for item in comparisons
    )
    scoped = any(min(p) <= fixture["window"]["start"] and max(p) >= fixture["window"]["end"] for _, p in front_points)
    gaps = bool(result.get("limitations")) or bool(re.search("缺口|待查|当前证据.{0,25}(?:仅|未|不足)|仍.{0,12}(?:补查|核实)|尚不能", body))
    return [
        check("frontend 峰值分钟及原值", front and peak["minute"] in body and contains_value(body, peak["value_us"])),
        check("frontend 短时尖峰", front and bool(re.search("尖峰|突增|短时", body))),
        check("operator 窗内持续高位", op and sustained),
        check("frontend 两个对照分钟的请求率", checked_rate and all(contains_value(body, v) for v in rate.values())),
        check("窗、采样覆盖及待查缺口", scoped and gaps and bool(re.search("采样|有效分钟|样本|分钟点", body))),
        check("根因保持未确认", result.get("root_cause_status") == "unresolved" and "根因" in body),
    ]


def recheck_sample(root, sample):
    raw = read_json(root / "sources" / (sample["source_id"] + ".json"))
    if raw is None:
        return False
    try:
        for part in sample["pointer"].split("/")[1:]:
            key = part.replace("~1", "/").replace("~0", "~")
            raw = raw[int(key)] if isinstance(raw, list) else raw[key]
        return raw == [sample["timestamp_ms"], sample["value"]]
    except (KeyError, ValueError, IndexError, TypeError):
        return False


def score_python(case, fixture_root, turns):
    directory = fixture_root / case
    fixture = read_json(directory / "case.json")
    if case == "prd50-dual-path":
        return dual_path(fixture, turns[0]["result"], directory)
    if case == "prd53-multiturn":
        return multiturn(fixture, turns, directory)
    if case == "prd56-peak-followup":
        return peak_followup(fixture, turns)
    return open_case(fixture, turns[0])
