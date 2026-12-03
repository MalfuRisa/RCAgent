"""Exact directional history coverage, original samples and conflict detection."""

import json
from collections import defaultdict
from dataclasses import dataclass
from decimal import ROUND_HALF_UP, Decimal

from .closeout_material import CloseoutMaterial, Fact, anchors, number_text
from .evidence_readiness import HISTORY_TOOL, Readiness
from .history_evidence import result_series
from .published_evidence import clock


STEP = 60
DATASET = "app-path"
METRIC_SCOPE = {
    "server_response_time": ("µs", "Avg(\x60rrt\x60) AS \x60server_response_time\x60"),
}


def route(source):
    server = (source.get("server_identity") or {}).get("serverInfo") or {}
    return tuple(source.get(key) for key in ("mcp_url", "configured_backend")) + (server.get("name"), server.get("version"))


def includes_window(observed, wanted):
    return bool(observed and wanted and all(type(window.get(key)) is int
                for window in (observed, wanted) for key in ("start", "end"))
                and observed["start"] <= wanted["start"] <= wanted["end"] <= observed["end"])


def request_matches(args, frame, *, contained=False):
    time = args.get("time") or {}
    window = frame.get("scope", {}).get("query_window")
    actual = {key: time.get(key) for key in ("start", "end")}
    matches_window = actual == window or (contained and includes_window(actual, window)
        and all(time % STEP == 0 for scope in (actual, window) for time in scope.values()))
    return bool(window and matches_window
                and not ({"window", "text"} & time.keys()) and time.get("tzOffsetMinutes", 480) == 480
                and args.get("datasetId") == DATASET and args.get("client") == frame.get("client")
                and args.get("metrics") == [frame.get("metric")] and args.get("server"))


@dataclass
class OriginalSeries:
    metadata: dict
    key: tuple
    series: object
    points_pointer: str

    @property
    def source_id(self):
        return self.series.source_id

    @property
    def historical(self):
        return "origin" in self.metadata

    @property
    def unit(self):
        return self.key[-2]

    @property
    def comparable_scope(self):
        # A per-minute sample has the same aggregate scope in two windows
        # only if their bounds align to the same minute grid.
        return (self.key[0], *self.key[3:]) if not (self.key[1] % STEP or self.key[2] % STEP) else self.key

    def at(self, outputs, minute):
        point = self.series.points.get(minute * 1000)
        if point and point["value"] is not None:
            original = outputs.materials.original(self.source_id, point["pointer"])
            if original == [minute * 1000, point["value"]]:
                return point
        return None

    def complete(self, minutes):
        return all(self.series.points.get(t * 1000, {}).get("value") is not None for t in minutes)


def parse_series(outputs, source, frame):
    """Accept only the known minute query contract and an explicit applied path."""
    if source.get("tool_name") != HISTORY_TOOL or source.get("status") != "ok" or source.get("mcp_source") != "business":
        return None
    args = source.get("arguments") or {}
    if not request_matches(args, frame, contained="origin" in source):
        return None
    raw = outputs.materials.original(source["source_id"], "")
    data = (raw.get("structuredContent") or {}).get("data") or {}
    metadata = data.get("queryMeta") or {}
    constructed = metadata.get("constructed") or {}
    if not constructed.get("appliedFilters"):
        return None
    metric = frame.get("metric")
    contract = METRIC_SCOPE.get(metric)
    if not contract:
        return None
    semantics = next((entry for entry in metadata.get("metricSemantics", []) if entry.get("metricKey") == metric), {})
    if (semantics.get("unit"), semantics.get("expression")) != contract:
        return None
    aggregation = semantics.get("aggregation")
    if aggregation != {"methods": ["Avg"], "percentile": None}:
        return None
    for key, series in result_series(source, data):
        if ((key[1], key[2]) != (args["time"]["start"], args["time"]["end"])
                or key[3:9] != (DATASET, "flow_metrics", "application_map", "1m", STEP, "path")
                or key[9:] != (metric, *contract)
                or series.path != (frame["client"], source["arguments"]["server"])):
            continue
        index = next(i for i, chart in enumerate(data["charts"]) if chart.get("metricKey") == metric
                     and chart.get("unit") == contract[0])
        chart = f"/structuredContent/data/charts/{index}"
        return OriginalSeries(source, key, series, chart + "/series/0/points")
    return None


def by_path(outputs, frame):
    groups = defaultdict(list)
    for source in (*outputs.historical_sources.values(), *outputs.sources.values()):
        try:
            series = parse_series(outputs, source, frame)
        except (KeyError, TypeError, ValueError, IndexError):
            continue
        if series:
            groups[series.series.path[1]].append(series)
    return groups


def reading(outputs, record, pointer, purpose, window, minute=None):
    source = record.metadata
    origin = source.get("origin") or {
        "run_id": outputs.run_id, "seq": outputs.turn_seq, "message_id": outputs.message_id,
    }
    return {
        "source_id": record.source_id, "pointer": pointer, "purpose": purpose,
        **origin, "minute": minute, "historical": record.historical,
        "observed_at": source.get("finished_at"),
        "source_window": {"start": record.key[1], "end": record.key[2]}, "calculation_window": window,
    }


def display_value(value, unit):
    published = Decimal(str(value))
    if unit == "µs" and published:
        return published.quantize(Decimal(1).scaleb(published.adjusted() - 5), rounding=ROUND_HALF_UP)
    return published


class SeriesCoverage:
    def __init__(self, outputs, frame, question):
        self.outputs, self.frame = outputs, frame
        self.window = frame["scope"]["query_window"]
        self.groups = by_path(outputs, frame)
        self.minutes = range(self.window["start"], self.window["end"] + 1, STEP)
        self.readiness = Readiness(kind="incident_series")
        self.material = CloseoutMaterial(question, self.window, self.readiness.kind)
        self.readiness.material = self.material
        self.frame_minute = frame.get("minute")
        self.anchor_key = None
        self.required = {}
        self.reads = []
        self.conflicts = []
        self.candidate_gaps = set()

    def queryable(self, path):
        return not any(
            source.get("mcp_call_started") and source.get("tool_name") == HISTORY_TOOL
            and (source.get("arguments") or {}).get("server") == path
            and request_matches(source["arguments"], self.frame)
            for source in self.outputs.sources.values()
        )

    def gap(self, path, detail, *, queryable=True):
        self.candidate_gaps.add(path)
        text = f"{self.frame['client']} → {path} {detail}"
        self.material.gaps.append(Fact(text + "。"))
        pending = queryable and self.queryable(path)
        self.readiness.missing(text, queryable=pending)
        if pending:
            self.required.setdefault(path, [])

    def add(self, text, records, *values, coverage=False):
        sources = list(dict.fromkeys(record["source_id"] for record in records))
        for sid in sources:
            if sid not in self.readiness.source_ids:
                self.readiness.source_ids.append(sid)
        for record in records:
            if record not in self.reads:
                self.reads.append(record)
        target = self.material.coverage if coverage else self.material.facts
        target.append(Fact(text, anchors(*values, *sources), sources, records[0]["pointer"]))
        self.readiness.covered.append(text)

    def candidates(self, path, minutes):
        records = self.groups.get(path, [])
        # Never combine one path across route, aggregation, window or storage families.
        keys = {record.comparable_scope for record in records}
        if len(keys) > 1:
            self.gap(path, "原文的数据来源或查询口径不同，无法直接复用")
            return []
        disagreements = []
        for minute in minutes:
            at_minute = [(record, point) for record in records if (point := record.at(self.outputs, minute))]
            if len({display_value(point["value"], record.unit) for record, point in at_minute}) > 1:
                disagreements.append((minute, at_minute))
        for minute, samples in disagreements[:3]:
            shown = "；".join(f"{number_text(point['value'])} {record.unit}（{record.source_id}）"
                             for record, point in samples)
            reads = [reading(self.outputs, record, point["pointer"], "conflict", self.window, minute)
                     for record, point in samples]
            self.conflicts.append({"server": path, "minute": minute,
                                   "observations": [{**ref, "value": point["value"]}
                                                    for ref, (_, point) in zip(reads, samples)]})
            self.add(f"{self.frame['client']} → {path} 在北京时间 {clock(minute, '%H:%M')} 的同口径原值冲突，"
                     f"分别为 {shown}，尚无可信修订依据，数值待核对。", reads,
                     clock(minute, "%H:%M"), *(point["value"] for _, point in samples))
        if disagreements:
            self.gap(path, f"同口径样本在 {len(disagreements)} 个必要分钟存在冲突", queryable=False)
            return []
        if self.frame["refresh"]:
            records = [record for record in records if not record.historical]
        return records

    def point(self, path, minute, records, label=""):
        for record in records:
            point = record.at(self.outputs, minute)
            if point:
                ref = reading(self.outputs, record, point["pointer"], label or "value", self.window, minute)
                return record, point["value"], ref
        return None

    def curve(self, path, *, report_coverage):
        records = self.candidates(path, self.minutes)
        selected = next((record for record in records if record.complete(self.minutes)), None)
        if selected is None:
            if path not in self.candidate_gaps:
                self.gap(path, "缺少首尾在内、逐分钟有效的原始曲线")
            return None
        if report_coverage:
            ref = reading(self.outputs, selected, selected.points_pointer, "window_coverage", self.window)
            self.add(f"{self.frame['client']} → {path} 的窗口曲线有 {len(self.minutes)} 个有效分钟点，"
                     f"包含起止分钟（{selected.source_id}）。", [ref], len(self.minutes), coverage=True)
            self.material.coverage.append(Fact(f"原始曲线可在 {selected.source_id} 的 {selected.points_pointer} 回读。"))
        return selected

    def peak(self):
        path = self.frame["anchor"]
        selected = self.curve(path, report_coverage=self.frame["mode"] == "peak" and self.frame["needs_curve"])
        if selected is None:
            return None
        samples = {minute: selected.series.points[minute * 1000]["value"] for minute in self.minutes}
        highest = max(samples.values())
        peaks = [minute for minute, value in samples.items() if value == highest]
        if len(peaks) != 1:
            self.gap(path, f"窗口内有 {len(peaks)} 个并列峰值分钟，请明确采用哪个分钟", queryable=False)
            return None
        self.anchor_key = selected.comparable_scope
        peak = peaks[0]
        for pointer, purpose in ((selected.points_pointer, "peak_window"), (selected.at(self.outputs, peak)["pointer"], "peak_anchor")):
            ref = reading(self.outputs, selected, pointer, purpose, self.window, peak)
            if ref not in self.reads:
                self.reads.append(ref)
        return peak

    def show_value(self, path, minute, selected, label):
        record, value, ref = selected
        t = clock(minute, "%H:%M")
        self.add(f"{self.frame['client']} → {path} 在北京时间 {t} 的{label}为 "
                 f"{number_text(value)} {record.unit}（{record.source_id}）。",
                 [ref], path, t, value, record.unit)

    def explain_peak_before(self, path, peak, minute, selected):
        record, value, target = selected
        anchor = next(ref for ref in self.reads if ref["purpose"] == "peak_anchor")
        self.material.relation = {
            "client": self.frame["client"], "server": path, "metric": self.frame["metric"],
            "window": self.window, "anchor": anchor, "target": target, "offset_seconds": -STEP,
            "text": f"{self.frame['client']} → {path} 的普通响应时延在北京时间 {clock(peak, '%H:%M')} 达峰。"
                    f"本问取它的前一分钟 {clock(minute, '%H:%M')}，"
                    f"{number_text(value)} {record.unit} 是 {clock(minute, '%H:%M')} 的值。",
        }

    def evaluate(self):
        mode, paths = self.frame["mode"], self.frame["required_paths"]
        minute = self.frame_minute
        if mode in {"peak", "peak_before"}:
            peak = self.peak()
            if peak is None:
                return self
            minute = peak - STEP if mode == "peak_before" else peak
        for path in paths:
            if mode == "series":
                self.curve(path, report_coverage=True)
                continue
            if mode == "minute" and self.frame["needs_curve"]:
                self.curve(path, report_coverage=True)
            compare = self.frame.get("compare") == path
            minutes = [minute - STEP, minute] if compare else [minute]
            candidates = self.candidates(path, minutes)
            if self.anchor_key and candidates and candidates[0].comparable_scope != self.anchor_key:
                self.gap(path, "与参照峰值的查询口径或来源不同，当前原值不足以作同口径对照")
                continue
            purpose = "minute" if mode == "peak" and path != self.frame["anchor"] else mode
            selected = self.point(path, minute, candidates, purpose)
            if selected:
                label = "窗口分钟峰值" if mode == "peak" and path == self.frame["anchor"] else "分钟值"
                if mode == "peak_before" and path == self.frame["anchor"]:
                    label = "峰前一分钟值"
                    self.explain_peak_before(path, peak, minute, selected)
                self.show_value(path, minute, selected, label)
                self.frame_minute = minute
            elif path not in self.candidate_gaps:
                self.gap(path, f"缺少北京时间 {clock(minute, '%H:%M')} 的有效分钟原值",
                         queryable=minute in self.minutes)
            if compare and selected:
                previous = self.point(path, minute - STEP, candidates, "previous_minute")
                if previous:
                    _, before, ref = previous
                    record, value, current = selected
                    delta = Decimal(str(value)) - Decimal(str(before))
                    direction = "下降" if delta < 0 else "上升" if delta > 0 else "持平"
                    before_clock = clock(minute - STEP, "%H:%M")
                    self.add(f"{path} 从 {before_clock} 的 {number_text(before)} {record.unit} "
                             f"{direction}至 {clock(minute, '%H:%M')} 的 {number_text(value)} {record.unit}"
                             f"（变化 {format(delta, ',')} {record.unit}，{ref['source_id']}）。",
                             [ref, current], path, before_clock, before, value, direction)
                else:
                    self.gap(path, "缺少上一分钟原值，无法判断升降", queryable=minute - STEP in self.minutes)
        return self

    def projection(self):
        return {
            "dataset": DATASET, "metric": self.frame["metric"], "step_seconds": STEP,
            "client": self.frame["client"], "requested_servers": self.frame["required_paths"],
            "minute": self.frame_minute, "window": self.window,
            "only_query_servers": list(self.required),
            "evidence": self.readiness.to_dict(),
            "origins": self.reads,
        }


def local_history_match(outputs, frame, name, arguments, current_source):
    if name != HISTORY_TOOL or frame.get("refresh") or not request_matches(arguments, frame):
        return None
    server = arguments["server"]
    window = frame["scope"]["query_window"]
    minutes = range(window["start"], window["end"] + 1, STEP)
    groups = by_path(outputs, frame).get(server, [])
    current_route = route(current_source)
    groups = [record for record in groups if record.historical and record.key[0][1:] == current_route
              and request_matches(record.metadata.get("arguments") or {}, frame)]
    if not groups or len({record.key for record in groups}) > 1:
        return None
    signatures = {json.dumps({t: val["value"] for t, val in record.series.points.items()}, sort_keys=True)
                  for record in groups}
    if len(signatures) != 1:
        return None
    return next((record.source_id for record in groups if record.complete(minutes)), None)
