"""Evidence and next checks for directed app-path investigations."""

import difflib
import re
from collections import defaultdict
from decimal import Decimal, ROUND_HALF_UP

from .closeout_material import Fact, number_text
from .evidence_questions import OPEN_GOAL, question_client
from .history_evidence import result_series, window_peak
from .published_evidence import clock

HISTORY = "insights_metric_history"
LATENCY = "server_response_time"
RATE = "request_rate"
ERROR = "client_error_ratio"
MINUTE = 60_000
METRICS = {
    LATENCY: ("µs", "Avg(\x60rrt\x60) AS \x60server_response_time\x60", "普通响应时延"),
    RATE: ("/s", "PerSecond(Avg(\x60request\x60)) AS \x60request_rate\x60", "请求率"),
    ERROR: ("%", "Avg(\x60client_error_ratio\x60) AS \x60client_error_ratio\x60", "客户端错误比例"),
}
TERMS = {RATE: re.compile("请求率|request_rate|QPS", re.I),
         ERROR: re.compile("错误率|错误比例|client_error_ratio")}
BLOCK_REASONS = {"awaiting_evidence": "尚未取得同路径同分钟原值", "missing_samples": "回执缺少有效分钟点",
                 "scope_mismatch": "回执口径无法核对", "tool_failed": "工具调用失败",
                 "conflict": "同口径分钟原值冲突，待核对", "inconsistent_scope": "多份原文的统计口径不同",
                 "available_original": "已有原文入口，待回读"}


def sources(outputs):
    return {**outputs.historical_sources, **outputs.sources}


def point_series(outputs, source, window):
    raw = outputs.materials.raw.get(source["source_id"]) or {}
    data = (raw.get("structuredContent") or {}).get("data") or {}
    args = source.get("arguments") or {}
    requested_time = args.get("time") or {}
    if (source.get("status") != "ok" or source.get("mcp_source") != "business"
            or source.get("tool_name") != HISTORY or args.get("datasetId") != "app-path"
            or not isinstance(data, dict)):
        return []
    meta = data.get("queryMeta") or {}
    if not (meta.get("constructed") or {}).get("appliedFilters"):
        return []
    if any(requested_time.get(key) != window[key] for key in ("start", "end")):
        return []
    parsed = result_series(source, data)
    return [(key, series) for key, series in parsed
            if key[1:9] == (window["start"], window["end"], "app-path", "flow_metrics",
                             "application_map", "1m", 60, "path")
            and key[9] in METRICS and key[10:] == METRICS[key[9]][:2]
            and series.path == (args.get("client"), args.get("server"))
            and all(series.path) and key[9] in (args.get("metrics") or [])]


def indexed_series(outputs, window, client):
    index = defaultdict(lambda: defaultdict(list))
    for source in sources(outputs).values():
        try:
            for key, series in point_series(outputs, source, window):
                if series.path[0] == client:
                    index[series.path][key[9]].append((key, series))
        except (AttributeError, TypeError, KeyError, ValueError):
            continue
    return index


def raw_point(outputs, source_id, point, timestamp):
    if not point or point["value"] is None:
        return None
    pointer = point["pointer"]
    if outputs.materials.original(source_id, pointer) != [timestamp, point["value"]]:
        return None
    source = outputs.sources.get(source_id) or outputs.historical_sources[source_id]
    return {"source_id": source_id, "pointer": pointer, "timestamp_ms": timestamp,
            "value": point["value"], "origin": (source.get("origin")
                or {"seq": outputs.turn_seq, "run_id": outputs.run_id, "message_id": outputs.message_id})}


def observations(outputs, records, timestamps):
    samples = []
    for time in timestamps:
        matches = [p for _, series in records if (p := raw_point(
            outputs, series.source_id, series.points.get(time), time))]
        if len({displayed(match["value"]) for match in matches}) > 1:
            return [], "conflict", [obs for _, series in records for t in timestamps
                                    if (obs := raw_point(outputs, series.source_id, series.points.get(t), t))]
        if matches:
            samples.append(matches[0])
    return samples, None, []


def displayed(value):
    number = Decimal(str(value))
    return number.quantize(Decimal(1).scaleb(number.adjusted() - 5), rounding=ROUND_HALF_UP) if number else number


def focal_peaks(outputs, index):
    for path, metrics in index.items():
        records = metrics.get(LATENCY, [])
        if not records or len({key for key, _ in records}) != 1:
            continue
        key, series = max(records, key=lambda record: sum(p["value"] is not None for p in record[1].points.values()))
        peak = window_peak(series, MINUTE)
        if not peak:
            continue
        time = peak["timestamp_ms"]
        times = (time - MINUTE, time, time + MINUTE)
        points, conflict, _ = observations(outputs, records, times)
        if conflict or [p["timestamp_ms"] for p in points] != list(times):
            continue
        before, current, after = (p["value"] for p in points)
        yield path, key[:9], time, points, current > 2 * max(before, after)


def source_entries(outputs, scope):
    entries = []
    for sid, source in sources(outputs).items():
        args = source.get("arguments") or {}
        time = args.get("time") or {}
        if source.get("tool_name") != HISTORY or args.get("datasetId") != "app-path":
            continue
        if ((args.get("client"), args.get("server")) == tuple(scope["path"])
                and all(time.get(k) == v for k, v in scope["window"].items())
                and scope["metric"] in (args.get("metrics") or [])):
            raw = outputs.materials.raw.get(sid) or {}
            data = (raw.get("structuredContent") or {}).get("data") or {}
            pointer = "/structuredContent/data/charts" if isinstance(data, dict) and isinstance(data.get("charts"), list) else ""
            entries.append({"source_id": sid, "pointer": pointer,
                            "status": source.get("status"), "error": source.get("error")})
    return entries


def comparison_text(item):
    before, current = item["observations"]
    unit, _, label = METRICS[item["scope"]["metric"]]
    path = " → ".join(item["scope"]["path"])
    when = [clock(sample["timestamp_ms"] // 1000, "%H:%M") for sample in (before, current)]
    values = [number_text(sample["value"]) for sample in (before, current)]
    delta = current["value"] - before["value"]
    direction = "下降" if delta < 0 else "上升" if delta > 0 else "持平"
    ids = "、".join(dict.fromkeys(sample["source_id"] for sample in (before, current)))
    text = f"{path} 的{label}从 {when[0]} 的 {values[0]} {unit} 到 {when[1]} 的 {values[1]} {unit}，{direction}（{ids}）。"
    if item["scope"]["metric"] == RATE and item.get("question_kind") == "latency_comparison":
        latency_at_peak = item["anchor"]["value"]
        inference = "这两点不支持该路径在时延峰值分钟发生同刻请求率上升" if delta <= 0 else "两者同刻上升提供相关线索"
        text += f"同路径 {when[1]} 的普通响应时延为 {number_text(latency_at_peak)} µs，{inference}，根因仍待查证。"
    if item["scope"]["metric"] == ERROR and item.get("question_kind") == "latency_comparison":
        text += f"{when[1]} 是同路径选定的时延峰值分钟。这里只说明两个对照点的错误比例变化，不能确认错误峰值或因果。"
    return text


def followup_key(scope):
    return (tuple(scope["path"]), scope["window"]["start"], scope["window"]["end"],
            scope["metric"], scope.get("minute"))


def covered_history_request(outputs, args, route):
    window = args.get("time") or {}
    metrics = set(args.get("metrics") or [])
    if (args.get("datasetId") != "app-path" or not args.get("client") or not args.get("server")
            or not metrics or not metrics <= METRICS.keys()
            or window.keys() - {"start", "end", "tzOffsetMinutes"} or window.get("tzOffsetMinutes", 480) != 480
            or any(type(window.get(key)) is not int or window[key] % 60 for key in ("start", "end"))
            or window["end"] <= window["start"]):
        return None
    index = indexed_series(outputs, window, args["client"]).get((args["client"], args["server"]), {})
    timestamps = range(window["start"] * 1000, window["end"] * 1000 + 1, MINUTE)
    identity = (route.get("server_identity") or {}).get("serverInfo") or {}
    route_key = ("business", route.get("mcp_url"), route.get("configured_backend"), identity.get("name"), identity.get("version"))
    complete = {}
    for metric in metrics:
        records = [item for item in index.get(metric, []) if item[0][0] == route_key]
        if not records:
            return None
        if any(len({displayed(series.points[t]["value"]) for _, series in records
                    if series.points.get(t, {}).get("value") is not None}) > 1 for t in timestamps):
            return None
        complete[metric] = {series.source_id for _, series in records if
                            all(series.points.get(t, {}).get("value") is not None for t in timestamps)}
    common = set.intersection(*complete.values())
    return next((sid for sid in sources(outputs) if sid in common), None)


class Followups:
    def __init__(self, outputs, question, window):
        self.outputs, self.question, self.window = outputs, question, window
        self.memory = outputs.turn_memory
        self.version = None
        self.items = []
        self.offered = set()

    def active(self):
        return bool(self.window and (OPEN_GOAL.search(self.question) or TERMS[ERROR].search(self.question)))

    def current(self):
        version = len(self.outputs.sources), len(self.outputs.task_results)
        if version != self.version:
            self.version = version
            self.items = self.collect() if self.active() else []
            self.outputs.investigation_checks = self.items
        return self.items

    def collect(self):
        frame = self.memory.frame if self.memory else {}
        client = question_client(self.question) or frame.get("client")
        if not client:
            return []
        window = {"start": self.window.start, "end": self.window.end}
        previous = self.memory.followups_for_scope() if self.memory else []
        saved = {followup_key(item["scope"]): item for item in previous}
        index = indexed_series(self.outputs, window, client)
        from context.incident_question import name_positions
        named = name_positions(self.question, {path[1] for path in index} | set(frame.get("paths", ())))
        if named:
            index = {path: metrics for path, metrics in index.items() if path[1] in named}
            saved = {key: item for key, item in saved.items() if item["scope"]["path"][1] in named}
        items = {}
        for path, signature, minute, latency, spike in focal_peaks(self.outputs, index):
            available = index[path]
            for metric, pattern in TERMS.items():
                if metric == ERROR and not (spike or metric in available or pattern.search(self.question)):
                    continue
                if metric == RATE and not (spike or pattern.search(self.question) or metric in available):
                    continue
                scope = {"path": list(path), "window": window, "minute": minute,
                         "dataset": "app-path", "step_seconds": 60, "metric": metric}
                key = followup_key(scope)
                items[key] = self.compare(scope, signature, available.get(metric, []), latency, saved.get(key))
        for key, old in saved.items():
            if key not in items:
                scope = old["scope"]
                records = index.get(tuple(scope["path"]), {}).get(scope["metric"], [])
                items[key] = self.task_status(scope, records, old)
        self.merge_tasks(items, index, client, window)
        return list(items.values())[:12]

    def compare(self, scope, signature, records, latency, old):
        metric, minute = scope["metric"], scope["minute"]
        path = " → ".join(scope["path"])
        before = clock((minute - MINUTE) // 1000, "%H:%M")
        peak = clock(minute // 1000, "%H:%M")
        question = f"核对 {path} 的{METRICS[metric][2]}从 {before} 到时延峰值分钟 {peak} 的变化"
        impact = "检验该路径的分钟对照是否支持同刻上升，保留其他归因边界"
        item = {"question": question, "decision_impact": impact, "scope": scope,
                "anchor": latency[1], "question_kind": "latency_comparison"}
        if old and old.get("decision_impact"):
            item["decision_impact"] = old["decision_impact"]
        aligned = [record for record in records if record[0][:9] == signature]
        if records and len(aligned) != len(records):
            return self.insufficient(item, "inconsistent_scope")
        samples, conflict, conflicting = observations(self.outputs, aligned, (minute - MINUTE, minute))
        if conflict:
            return self.insufficient(item | {"observations": conflicting}, conflict)
        if len(samples) != 2:
            if not aligned and old and old.get("status") == "blocked" and not source_entries(self.outputs, scope):
                return item | {"status": "blocked", "reason": old["reason"], "originals": [],
                               "previous_blockers": old.get("previous_blockers", old.get("originals", []))}
            return self.insufficient(item | {"observations": samples}, "missing_samples" if aligned else None)
        item.update(status="checked", observations=samples,
                    originals=[{"source_id": ref["source_id"], "pointer": ref["pointer"]} for ref in samples])
        item["finding"] = comparison_text(item)
        return item

    def insufficient(self, item, reason=None):
        entries = source_entries(self.outputs, item["scope"])
        attempts = [entry for entry in entries if entry["source_id"] in self.outputs.sources]
        if reason is None:
            reason = ("tool_failed" if any(e["status"] != "ok" for e in attempts) else
                      "scope_mismatch" if attempts else "awaiting_evidence")
        status = "blocked" if reason in {"tool_failed", "scope_mismatch", "conflict", "inconsistent_scope"} or (
            reason == "missing_samples" and attempts) else "needs_query"
        return item | {"status": status, "reason": reason, "originals": entries[-4:]}

    def task_status(self, scope, records, old):
        item = {key: value for key, value in old.items() if key in {
            "scope", "question", "decision_impact", "completion_criteria", "task_id", "question_kind"}}
        if not records or not any(point["value"] is not None for _, series in records for point in series.points.values()):
            return self.insufficient(item, "missing_samples" if records else None)
        entries = [entry for entry in source_entries(self.outputs, scope) if entry["status"] == "ok"]
        return item | {"status": "readable", "reason": "available_original", "originals": entries[-4:]}

    def merge_tasks(self, items, index, client, window):
        known_paths = {path for path in index}
        for source in sources(self.outputs).values():
            args = source.get("arguments") or {}
            if args.get("client") == client and args.get("server"):
                known_paths.add((client, args["server"]))
        for task in self.outputs.task_results[-8:]:
            spec = task["spec"]
            question = spec["question"]
            if HISTORY not in spec.get("tools", []) or spec.get("window") != window:
                continue
            for path in sorted(known_paths):
                if path[1] not in question:
                    continue
                for metric, pattern in TERMS.items():
                    if not pattern.search(question):
                        continue
                    scope = {"path": list(path), "window": window, "dataset": "app-path",
                             "step_seconds": 60, "metric": metric, "minute": None}
                    existing = next((item for item in items.values() if item["scope"]["path"] == list(path)
                                     and item["scope"]["metric"] == metric), None)
                    details = {"task_id": task["task_id"], "completion_criteria": spec.get("completion_criteria"),
                               "decision_impact": spec.get("decision_impact")}
                    if existing:
                        existing.update({key: value for key, value in details.items() if value})
                    else:
                        items[followup_key(scope)] = self.task_status(scope, index.get(path, {}).get(metric, []),
                            {"scope": scope, "question": question, **details})

    def next_check(self, tools):
        def priority(item):
            return (item["status"] != "readable",
                    not TERMS[item["scope"]["metric"]].search(self.question))

        for item in sorted(self.current(), key=priority):
            status = item["status"]
            if not (status == "readable" and "read_material" in tools or status == "needs_query" and HISTORY in tools):
                continue
            # Unrelated healthy paths and newly arrived catalog/list receipts
            # do not reopen a previously suggested check.
            key = (followup_key(item["scope"]), status, tuple(sorted(e["source_id"] for e in item["originals"])))
            if key not in self.offered:
                self.offered.add(key)
                return item
        return None

    def projection(self):
        items = self.current()
        return {"checked_comparisons": [item for item in items if item["status"] == "checked"],
                "pending_checks": [item for item in items if item["status"] != "checked"],
                "contract": "同刻对照只绑定自己的有向路径与采样分钟。已核对原值直接用于判断，待回读先读原文，实际缺值才派工。"}

    def archive(self):
        if not self.current():
            return
        if "investigation-checks.json" in self.outputs.paths:
            return
        view = self.projection()
        self.outputs.paths["investigation-checks.json"] = self.outputs.save("investigation-checks.json", view)
        read = set()
        for item in view["checked_comparisons"]:
            for observation in [item.get("anchor"), *item["observations"]]:
                if not observation:
                    continue
                key = observation["source_id"], observation["pointer"]
                if key in read:
                    continue
                read.add(key)
                self.outputs.event("investigation_original_read", "system", observation, source_id=key[0])

    def facts(self):
        explicit = {metric for metric, pattern in TERMS.items() if pattern.search(self.question)}
        return [Fact(item["finding"], source_ids=list(dict.fromkeys(p["source_id"] for p in item["observations"])),
                     pointer=item["observations"][-1]["pointer"])
                for item in self.current() if item["status"] == "checked"
                and (not explicit or item["scope"]["metric"] in explicit)]

    def gaps(self):
        gaps = []
        for check in self.current():
            if check["status"] == "checked":
                continue
            sources = list(dict.fromkeys(item["source_id"] for item in check["originals"]))
            suffix = f"（{'、'.join(sources)}）" if sources else ""
            if check["reason"] == "conflict":
                distinct = {(obs["timestamp_ms"], obs["value"], obs["source_id"]) for obs in check["observations"]}
                suffix = "，" + "、".join(f"{clock(t // 1000, '%H:%M')} {number_text(value)} "
                                         f"{METRICS[check['scope']['metric']][0]}（{sid}）"
                                         for t, value, sid in sorted(distinct)[:6])
            gaps.append(Fact(check["question"] + "，" + BLOCK_REASONS[check["reason"]] + suffix + "。",
                             source_ids=sources))
        return gaps
