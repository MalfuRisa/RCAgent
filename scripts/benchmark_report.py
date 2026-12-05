"""Read benchmark product archives and render the measured and projected results."""

import argparse
import json
import statistics
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from benchmark_facts import read_json, score_python


def timeline(root):
    path = root / "events.jsonl" if root else None
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines()] if path and path.is_file() else []


def intervals(events, begins, ends, key):
    starts, matched = {}, []
    for e in events:
        code = e["type"]
        ident = key(e)
        if not ident:
            continue
        if code == begins:
            starts[ident] = e
        elif code == ends and ident in starts:
            first = starts.pop(ident)
            matched.append((first["elapsed_seconds"], e["elapsed_seconds"], first.get("payload", {}).get("tool")))
    return matched


def waves(spans):
    groups = []
    for start, end, _ in sorted(spans, key=lambda row: row[:2]):
        if not groups or start >= groups[-1][1]:
            groups.append([start, end, 1])
        else:
            groups[-1][1] = max(groups[-1][1], end)
            groups[-1][2] += 1
    return groups


def duration(spans):
    return sum(end - start for start, end, _ in waves(spans))


def time_components(events, go):
    if go:
        model = [(e["elapsed_seconds"] - e["payload"]["duration_seconds"], e["elapsed_seconds"], None)
                 for e in events if e["type"] == "model_round_finished"]
        key = lambda e: e.get("payload", {}).get("query_id")
    else:
        model = intervals(events, "model_send_started", "model_response", lambda e: e.get("model_round_id"))
        key = lambda e: e.get("call_id")
    mcp = intervals(events, "mcp_call_started", "tool_result", key)
    return {"model_seconds": duration(model), "mcp_nonmodel_seconds": duration(model + mcp) - duration(model),
            "mcp_waves": [{"calls": n, "local_seconds": last - first} for first, last, n in waves(mcp)]}


def cache_stats(usage, go=False):
    if go:
        outcome = {key: usage.get(key) for key in ("input_tokens", "output_tokens", "cache_read_tokens", "cache_hit_rate")}
        if not usage.get("usage_rounds"):
            outcome.update(input_tokens=None, output_tokens=None)
        if not usage.get("cache_usage_rounds"):
            outcome.update(cache_read_tokens=None)
        return outcome
    known = [u for u in usage if u.get("input_tokens") is not None and u.get("output_tokens") is not None]
    cached = [u for u in known if u.get("input_token_details", {}).get("cache_read") is not None]
    cache_read = sum(u["input_token_details"]["cache_read"] for u in cached)
    cache_input = sum(u["input_tokens"] for u in cached)
    return {
        "input_tokens": sum(u["input_tokens"] for u in known) if known else None,
        "output_tokens": sum(u["output_tokens"] for u in known) if known else None,
        "cache_read_tokens": cache_read if cached else None,
        "cache_hit_rate": cache_read / cache_input if cache_input else None,
    }


def python_turn(meta):
    filename = Path(meta["result"]) if meta.get("result") else None
    root = filename.parent if filename else None
    result = read_json(filename, {})
    events = timeline(root)
    completed = read_json(Path(meta["cli_directory"]) / "response-completed.json", {}) if meta["cli_directory"] else {}
    usage = read_json(root / "usage.json", []) if root else []
    totals = cache_stats(usage)
    closeout = next((e["elapsed_seconds"] for e in events if e["type"] == "closeout_started"), None)
    sends = [e for e in events if e["type"] == "model_send_started"]
    draft_ids = {e.get("model_round_id") for e in sends if closeout is not None and e["elapsed_seconds"] >= closeout}
    draft = cache_stats([u for u in usage if u.get("model_round_id") in draft_ids])
    metrics = {
        **totals, **time_components(events, False),
        "elapsed_seconds": completed.get("elapsed_seconds"),
        "process_seconds": meta["process_seconds"] if meta["cli_directory"] else None,
        "model_rounds": len({e["model_round_id"] for e in sends if e.get("model_round_id")}) if events else None,
        "business_queries": result.get("execution_counts", {}).get("remote_business_calls"),
        "all_mcp_calls": sum(e["type"] == "mcp_call_started" for e in events) if events else None,
        "draft_cache_hit_rate": draft["cache_hit_rate"],
        "draft_producer": result.get("draft_producer"),
        "separate_draft_rounds": result.get("execution_counts", {}).get("closeout_rounds"),
        "archive": str(root) if root else None,
        "status": result.get("answer_status"),
        "unmatched_queries": meta["unmatched_queries"],
        "exit_code": meta["exit_code"],
    }
    return {"metrics": metrics, "result": result, "archive": root}


def go_turn(meta):
    root = Path(meta["archive"])
    result = read_json(root / "result.json", {})["final_report"]
    totals = cache_stats(result["token_usage"], go=True)
    draft = cache_stats(result["draft_token_usage"], go=True)
    return {
        **meta["go"], **totals, **time_components(timeline(root), True),
        "draft_cache_hit_rate": draft["cache_hit_rate"],
        "archive": str(root),
        "status": result["answer_status"],
        "intent": [round["usage"].get("output_tokens") for round in result["model_usage"]
                   if round["role"] == "intent" and round["usage"].get("reported")],
    }


def old_intent(reference):
    summary = read_json(reference, {})
    result = {}
    for case in summary.get("cases", []):
        for turn in case["turns"]:
            path = Path(turn["archive"]) / "result.json"
            usage = read_json(path, {}).get("final_report", {}).get("model_usage", [])
            result[(case["id"], turn["turn"])] = [row["usage"]["output_tokens"] for row in usage
                                                   if row["role"] == "intent" and row["usage"].get("reported")]
    return result


def historical(fixture_root, rows):
    def origin(case):
        return Path(read_json(fixture_root / case / "case.json")["origin"])

    multi = fixture_root / "prd53-multiturn" / "reference" / "verification.json"
    observed = read_json(multi)["turns"]
    local = {row["turn"]: row["python"] for row in rows if row["case"] == "prd53-multiturn"}
    anchors, inbound_business, concurrent = [], [], []
    for item in observed:
        seq = item["seq"]
        path = origin("prd53-multiturn") / f"turn-{seq}" / "graph"
        events = timeline(path)
        model = time_components(events, False)["model_seconds"]
        anchors.append({"turn": seq, "historical_cli_seconds": item["cli_seconds"], "historical_model_seconds": model,
                        "historical_mcp_calls": sum(item["outgoing_tools"].values()),
                        "local_cli_seconds": local[seq]["elapsed_seconds"], "local_model_seconds": local[seq]["model_seconds"],
                        "local_mcp_calls": local[seq]["all_mcp_calls"], "events": str(path / "events.jsonl")})
        inbound_business.extend(mcp_anchor(events, path))
    dual = origin("prd50-dual-path") / "path-prd50" / "graph"
    concurrent.extend(mcp_anchor(timeline(dual), dual))
    dual_waves = waves([(item["start"], item["end"], item["tool"]) for item in concurrent])
    pure = [r for r in anchors if r["turn"] in (2, 4) and r["historical_mcp_calls"] == r["local_mcp_calls"] == 0]
    model_seconds = sum(r["local_model_seconds"] for r in pure)
    k = sum(r["historical_model_seconds"] for r in pure) / model_seconds if len(pure) == 2 and model_seconds else None
    e2e_seconds = sum(r["local_cli_seconds"] or 0 for r in pure)
    k_end = sum(r["historical_cli_seconds"] for r in pure) / e2e_seconds if len(pure) == 2 and e2e_seconds else None
    pair = [end - start for start, end, n in dual_waves if n == 2]
    return {
        "verification": str(multi), "model_anchors": anchors, "k_model": k, "k_e2e_reference": k_end,
        "single_business_call_samples": inbound_business, "dual_path_samples": concurrent,
        "t_mcp_single": statistics.median(r["seconds"] for r in inbound_business) if inbound_business else None,
        "t_mcp_pair_wave": statistics.median(pair) if pair else None,
    }


def mcp_anchor(events, root):
    return [{"tool": tool, "seconds": end - start, "start": start, "end": end,
             "events": str(root / "events.jsonl")}
            for start, end, tool in intervals(events, "mcp_call_started", "tool_result", lambda e: e.get("call_id"))
            if tool == "insights_metric_history"]


def projection(row, anchor):
    before, model, local_mcp = (row.get(key) for key in ("elapsed_seconds", "model_seconds", "mcp_nonmodel_seconds"))
    scale, single, pair = (anchor[key] for key in ("k_model", "t_mcp_single", "t_mcp_pair_wave"))
    if None in (before, model, local_mcp, scale, single, pair):
        expected = None
    else:
        next_mcp = sum((wave["calls"] // 2) * pair + (wave["calls"] % 2) * single for wave in row["mcp_waves"])
        expected = max(0, before - model - local_mcp) + scale * model + next_mcp
    return {key: row.get(key) for key in ("input_tokens", "output_tokens", "cache_read_tokens",
                                           "cache_hit_rate", "draft_cache_hit_rate")} | {"estimated_seconds": expected}


def record_results(measured, fixtures, before):
    rows, cases = [], []
    for item in measured:
        case = item["id"]
        py = [python_turn(turn) for turn in item["python"]]
        go = {turn["turn"]: go_turn(turn) for turn in item["go"]["turns"]}
        for meta, p in zip(item["python"], py):
            seq = meta["turn"]
            rows.append({"case": case, "turn": seq, "python": p["metrics"], "go": go.get(seq, {}),
                         "old_intent_output_tokens": before.get((case, seq), [])})
        facts = item["go"]["checks"] or []
        criteria = [f for f in facts if not f["check"].startswith("完整交付第") and "未匹配录制查询" not in f["check"]]
        python_checks = score_python(case, fixtures, py)
        cases.append({
            "case": case, "go_facts": criteria, "python_facts": python_checks,
            "go_pass": bool(criteria) and all(f["passed"] for f in facts) and not item.get("go_error"),
            "python_pass": all(f["passed"] for f in python_checks)
                and all(p["metrics"]["status"] == "completed" and p["metrics"]["exit_code"] == 0 for p in py),
            "go_other_checks": [f for f in facts if f not in criteria],
        })
    return rows, cases


def fmt(x, precision=3):
    return "缺" if x is None else (f"{x:.{precision}f}" if isinstance(x, float) else str(x))


def percent(x):
    return "缺" if x is None else f"{x:.1%}"


def values(row, mode):
    time_key = "elapsed_seconds" if mode == "local" else "estimated_seconds"
    fields = [fmt(row.get(time_key))]
    if mode == "local":
        fields.extend(fmt(row.get(k)) for k in ("model_rounds", "business_queries", "all_mcp_calls"))
    fields.extend(fmt(row.get(k)) for k in ("input_tokens", "output_tokens", "cache_read_tokens"))
    fields.extend(percent(row.get(k)) for k in ("cache_hit_rate", "draft_cache_hit_rate"))
    return fields


def render(data):
    out = ["# RCAgent 同条件性能对账", "",
           "## 思考优化前后对比", "",
           "阿里云 Token Plan 同一个 deepseek-v4.1-flash-1017 模型。Go Fast 关闭思考，Strong 使用 medium，Python 走既有单模型默认配置。只保存配置模式、耗时和用量统计。", "",
           "| 真实最小请求 | HTTP | 毫秒 | 输入 Token | 输出 Token |",
           "| --- | ---: | ---: | ---: | ---: |"]
    for row in data["provider_probes"]:
        out.append(f"| {row['mode']} | {row['status']} | {row['ms']} | {row['input']} | {row['output']} |")
    out.extend(["", "| 案例 | 轮 | 改造前 intent 输出 Token | 改造后 intent 输出 Token |",
                "| --- | ---: | ---: | ---: |"])
    for r in data["local"]:
        before = "/".join(map(str, r["old_intent_output_tokens"])) or "缺"
        after = "/".join(map(str, r["go"].get("intent", []))) or "缺"
        out.append(f"| {r['case']} | {r['turn']} | {before} | {after} |")
    out.extend(["", f"改造前用量取自同一模型的已归档回放。[历史真模型回放](<{data['before']}>)", "",
                "## 【本地同条件实测】", "",
                "每组 Go 与 Python 在同一台 Windows 主机顺序运行，共用同一 HTTP MCP 监听地址、录制实参与响应。Python 从现有 CLI 导入产品图，通过工具 Schema 看到录制参数示例。Go 保留现有回放参数提示。定向复测保留整组配对，部分复测与其他案例重叠。供应商负载与共享缓存会影响耗时，每个缓存率使用本次回包。", "",
                "业务与全部 MCP 统计实际启动的 tools/call。Go 计时从准入到交付，Python 从读入问题到完整输出，均包含初始化与发现。JSON 的 process_seconds 另记 Python 进程总时间。", "",
                "| 案例 | 轮 | 端 | 秒 | 模型轮 | 业务 | MCP | 输入 | 输出 | 缓存读 | 整体命中 | 成稿命中 |",
                "| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |"])
    for r in data["local"]:
        for engine in ("go", "python"):
            out.append("| " + " | ".join([r["case"], str(r["turn"]), engine, *values(r[engine], "local")]) + " |")
    inline = [f"{r['case']} 第 {r['turn']} 轮" for r in data["local"]
              if r["python"]["separate_draft_rounds"] == 0 and r["python"]["draft_producer"] == "planner_synthesis"]
    out.extend(["", "缓存率使用有缓存计数回包的缓存读取 Token 总和除以其输入 Token 总和。成稿只计独立成稿阶段的模型回包。"])
    if inline:
        out.append(f"Python 的 {'、'.join(inline)} 由 Planner 直接生成报告，独立成稿缓存率记为「缺」。")
    out.extend(["",
                "### 28 项核对", "",
                f"Go 完成 {data['go_cases_passed']}/5 组，符合 {data['go_facts_passed']}/28 项。"
                f"Python 符合 {data['python_cases_passed']}/5 组完整门槛，符合 {data['python_facts_passed']}/28 项。", "",
                "| 案例 | Go | Python | 未通过项 |", "| --- | ---: | ---: | --- |"])
    for c in data["facts"]:
        g, p = c["go_facts"], c["python_facts"]
        failed = [engine + " " + item["check"] for engine, checks in (("Go", g + c["go_other_checks"]), ("Python", p))
                  for item in checks if not item["passed"]]
        out.append(f"| {c['case']} | {sum(x['passed'] for x in g)}/{len(g)} | {sum(x['passed'] for x in p)}/{len(p)} | "
                   + ("、".join(failed) or "—") + " |")
    a = data["anchors"]
    out.extend(["", "## 【内网等比例推演】", "",
                "按 PRD53 第 2、4 轮，两端均为 0 次 MCP 出站，取 Python 旧内网模型阶段耗时总和除以本机模型阶段耗时总和。模型阶段用发送到响应的事件间隔，CLI 耗时比只作交叉参考。", "",
                "| PRD53 轮 | 内网 CLI 秒 | 本地 CLI 秒 | 内网模型秒 | 本地模型秒 |",
                "| ---: | ---: | ---: | ---: | ---: |"])
    for r in a["model_anchors"]:
        out.append("| " + " | ".join(fmt(r[k]) for k in ("turn", "historical_cli_seconds", "local_cli_seconds", "historical_model_seconds", "local_model_seconds")) + " |")
    out.extend(["",
                f"- 模型折算系数 k_model = {fmt(a['k_model'])}，0 出站 CLI 耗时比 = {fmt(a['k_e2e_reference'])}。[PRD53 历史验收](<{a['verification']}>)",
                f"- 单次 T_mcp = {fmt(a['t_mcp_single'])} 秒，取 PRD53 第 1、3 轮业务工具同 call_id 的开始到结果时间中位数。两次并发波次 = {fmt(a['t_mcp_pair_wave'])} 秒，来自 PRD50 双路径实际重叠区段。各事件文件和样本在 JSON 中列明。",
                "- 端到端估计 = max(0, 本地端到端 − 本地模型忙碌 − 本地 MCP 非重叠耗时) + k_model × 本地模型忙碌 + 预计 MCP 波次耗时。时间取区间并集，同波次按每两条合一个双调用波次，单余项用单次延迟。模型和 MCP 的重叠按串行替换估计，保留其他本地开销。",
                "- Token 和缓存沿用同条件实测用量，假设提示、调用路径和缓存条件相同。实际内网模型的输出及命中率仍取决于部署。", "",
                "| 案例 | 轮 | 端 | 推演秒 | 输入 | 输出 | 缓存读 | 整体命中 | 成稿命中 |",
                "| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |"])
    for r in data["projection"]:
        for engine in ("go", "python"):
            out.append("| " + " | ".join([r["case"], str(r["turn"]), engine, *values(r[engine], "projection")]) + " |")
    out.extend(["", "## 实测归档", ""])
    for path in data["measurements"]:
        file = Path(path)
        out.append(f"- [{file.parent.name}](<{file.as_posix()}>)")
    return "\n".join(out) + "\n"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--measurements", type=Path, required=True)
    parser.add_argument("--fixtures", type=Path, required=True)
    parser.add_argument("--before", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--supplement", type=Path, action="append", default=[])
    parser.add_argument("--probes", type=Path)
    options = parser.parse_args()
    fixtures = options.fixtures.resolve()
    before = options.before.resolve()
    measured = read_json(options.measurements)
    if not measured:
        parser.error("measurements.json has no completed cases")
    replacements = {row["id"]: row for path in options.supplement for row in read_json(path)}
    measured = [replacements.get(row["id"], row) for row in measured]
    rows, cases = record_results(measured, fixtures, old_intent(before))
    anchors = historical(fixtures, rows)
    data = {
        "measurements": [str(path.resolve()) for path in [options.measurements, *options.supplement]], "before": before.as_posix(),
        "provider_probes": read_json(options.probes) if options.probes else [
            {"mode": "默认", "status": 200, "ms": 1195, "input": 52, "output": 91},
            {"mode": "off + JSON", "status": 200, "ms": 496, "input": 27, "output": 8},
            {"mode": "medium", "status": 200, "ms": 692, "input": 52, "output": 68},
            {"mode": "on", "status": 200, "ms": 720, "input": 52, "output": 84},
        ],
        "local": rows, "facts": cases, "anchors": anchors,
        "projection": [{"case": r["case"], "turn": r["turn"],
                        "go": projection(r["go"], anchors), "python": projection(r["python"], anchors)} for r in rows],
    }
    for runtime in ("go", "python"):
        data[runtime + "_facts_passed"] = sum(f["passed"] for c in cases for f in c[runtime + "_facts"])
        data[runtime + "_cases_passed"] = sum(c[runtime + "_pass"] for c in cases)
    options.output.mkdir(parents=True, exist_ok=True)
    (options.output / "benchmark.json").write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    (options.output / "benchmark.md").write_text(render(data), encoding="utf-8")
    print("Go", data["go_cases_passed"], data["go_facts_passed"],
          "Python", data["python_cases_passed"], data["python_facts_passed"])


if __name__ == "__main__":
    main()
