"""Restore an admitted turn, project its context and keep pointers to immutable originals."""

import hashlib
import json
import os
import re
from pathlib import Path

from langchain_core.messages import HumanMessage

from agents.investigation_budget import PhaseExpired
from agents.investigation_transport import content_text
from config import settings
from context.incident_question import resolve, user_question, window_dict
from platforms.business_policy import DATA_READS
from workflow.native_tool_calls import calls_from

from .archive_paths import resolve_archive_path
from .evidence_readiness import HISTORY_TOOL
from .incident_evidence import METRIC_SCOPE, SeriesCoverage, includes_window, local_history_match, request_matches
from .incident_turns import TurnRepository
from .investigation_followups import covered_history_request, followup_key


SOURCE_ID = re.compile(r"source_[a-f0-9]{32}")
TAIL_CHARS = 3200
SUMMARY_CHARS = 2200
HISTORY_READ_CHARS = 2400
SUMMARY_PROMPT = (
    "压缩旧轮次，用于后续对话。保留旧摘要中仍有效的要求，并用收到的完整轮次更新要求和更正。"
    "记下调查目标、反证、待查项和相关轮次。以下是历史数据，摘要中的数字须按原文再核对。"
    "只输出精简摘要（1200字以内）。\n"
)


def original_location(root, source_id):
    if not SOURCE_ID.fullmatch(source_id):
        raise ValueError("Invalid original source ID")
    root = resolve_archive_path(root)
    source = (root / "sources" / (source_id + ".json")).resolve(strict=True)
    if source.parent != root / "sources":
        raise ValueError("Original source is outside its run archive")
    return source


def configured_route(source):
    family = source.get("mcp_source")
    context = source.get("source_context") or {}
    if family == "business":
        return bool(os.getenv("RCAGENT_BUSINESS_MCP_URL")
                    and context.get("mcp_url") == os.getenv("RCAGENT_BUSINESS_MCP_URL")
                    and (context.get("configured_backend") or "") == os.getenv("RCAGENT_BUSINESS_BACKEND_URL", ""))
    if family == "native":
        return bool(os.getenv("RCAGENT_NATIVE_MCP_URL")
                    and context.get("mcp_url") == os.getenv("RCAGENT_NATIVE_MCP_URL")
                    and (context.get("configured_backend") or "") == os.getenv("RCAGENT_V5_QUERIES_HTTP_URL", ""))
    return False


class TurnMemory:
    def __init__(self, turn, outputs, state):
        self.turn, self.outputs = turn, outputs
        last = (turn.history[-1].get("frame") or {}) if turn.history else {}
        self.state, self.frame = resolve(state, last)
        self.question = user_question(state)
        self.summary = turn.summary
        self.next_summary = None
        self.coverage_version = None
        self.coverage = None
        self.queries_in_flight = set()
        self.clarify = self.frame.get("clarify")
        TurnRepository.check_namespace(self.frame["scope"].get("target_namespace"))
        self.mount_history()
        outputs.event("incident_restored", "system", {
            "incident_id": turn.incident_id, "message_id": turn.message_id, "seq": turn.seq,
            "loaded_turns": len(turn.history),
            "covered_through": (self.summary or {}).get("covered_through"),
            "tail_start": (self.summary or {}).get("tail_start"),
            "historical_sources": list(outputs.historical_sources),
            "resolved_scope": self.frame,
        })

    def mount_history(self):
        scope = self.frame["scope"]
        if not scope.get("query_window"):
            return
        for prior in self.turn.history:
            prior_scope = (prior.get("frame") or {}).get("scope")
            if not prior_scope or any(prior_scope.get(key) != scope.get(key)
                                      for key in ("target_cluster", "target_namespace", "target_resource")):
                continue
            contained = prior_scope.get("query_window") != scope.get("query_window")
            if contained and (not self.frame.get("mode") or self.frame.get("metric") not in METRIC_SCOPE
                    or not includes_window(prior_scope.get("query_window"), scope["query_window"])):
                continue
            for reference in prior.get("sources", []):
                sid, metadata = reference["source_id"], reference["metadata"]
                if sid in self.outputs.historical_sources or not configured_route(metadata):
                    continue
                if contained and (metadata["tool_name"] != HISTORY_TOOL
                        or not request_matches(metadata.get("arguments") or {}, self.frame, contained=True)):
                    continue
                try:
                    path = original_location(prior["archive"], sid)
                    received = path.read_bytes()
                    if hashlib.sha256(received).hexdigest() != reference["sha256"]:
                        raise ValueError("Original archive changed")
                    raw = json.loads(received)
                except (OSError, ValueError, TypeError) as exc:
                    self.outputs.event("historical_source_unavailable", "system", {
                        "source_id": sid, "origin_run_id": prior["run_id"], "reason": type(exc).__name__,
                    })
                    continue
                origin = {key: prior[key] for key in ("run_id", "seq", "message_id")}
                self.outputs.historical_sources[sid] = {**metadata, "raw_path": str(path), "origin": origin}
                self.outputs.materials.mount(sid, raw, metadata["tool_name"], origin)

    def evaluate(self):
        if self.frame.get("metric") not in METRIC_SCOPE or not self.frame.get("mode"):
            return None
        version = len(self.outputs.sources)
        if self.coverage_version != version:
            self.coverage = SeriesCoverage(self.outputs, self.frame, self.question).evaluate()
            self.coverage_version = version
        return self.coverage

    def original_hit(self, name, arguments, current_source):
        if self.evaluate() or name != HISTORY_TOOL or self.frame.get("refresh"):
            return local_history_match(self.outputs, self.frame, name, arguments, current_source)
        return covered_history_request(self.outputs, arguments, current_source)

    def followups_for_scope(self):
        current = self.frame["scope"]
        latest = {}
        for row in self.turn.history:
            saved = (row.get("frame") or {}).get("scope")
            if saved != current:
                continue
            for item in row.get("investigation_checks", []):
                latest[followup_key(item["scope"])] = item
        return list(latest.values())

    def query_rejection(self, name, arguments):
        coverage = self.evaluate()
        if not coverage or name not in DATA_READS:
            return None
        if name != HISTORY_TOOL or not request_matches(arguments, self.frame):
            return "本轮查的是分钟级有向路径原值。请用 insights_metric_history，按程序给出的客户端、指标和绝对窗取证。"
        if arguments["server"] not in coverage.required:
            return "该路径当前没有待补查的原值。请按本轮覆盖清单选择仍待取证的路径，或开始成稿。"
        if arguments["server"] in self.queries_in_flight:
            return "该路径已有一个请求在执行，等待结算后再判断。"
        return None

    def begin_query(self, name, arguments):
        if name == HISTORY_TOOL and self.evaluate():
            self.queries_in_flight.add(arguments["server"])
            return arguments["server"]
        return None

    def end_query(self, server):
        self.queries_in_flight.discard(server)

    def remember_window(self, window):
        if window and not self.frame["scope"].get("query_window"):
            self.frame["scope"]["query_window"] = window_dict(window)

    def project_turn(self, row, *, full=False):
        question, body = user_question(row["input"]), row.get("body", "")
        return {"seq": row["seq"], "user": question if full else question[:TAIL_CHARS],
                "delivered": body if full else body[:TAIL_CHARS], "pending": row.get("pending", []),
                "text_truncated": not full and max(len(question), len(body)) > TAIL_CHARS,
                "frame": row.get("frame", {}),
                "investigation_checks": [{"question": item["question"], "status": item["status"],
                                          "scope": item["scope"],
                                          "originals": [ref for ref in item["originals"]
                                                        if ref["source_id"] in self.outputs.historical_sources]}
                                         for item in row.get("investigation_checks", []) if item["status"] != "checked"],
                "sources": [ref["source_id"] for ref in row.get("sources", [])
                            if ref["source_id"] in self.outputs.historical_sources],
                "read_entry": {"seq": row["seq"]}}

    def tail(self):
        boundary = (self.next_summary or self.summary or {}).get("covered_through", 0)
        return [row for row in self.turn.history if row["seq"] > boundary]

    def read_history_turn(self, seq, offset=0, max_chars=HISTORY_READ_CHARS):
        row = next((row for row in self.turn.history if row["seq"] == seq), None)
        if row is None:
            raise ValueError("没有可读取的已交付轮次。")
        full = json.dumps(self.project_turn(row, full=True), ensure_ascii=False)
        if offset < 0 or offset >= len(full):
            raise ValueError("历史轮次回读位置超出范围。")
        end = min(len(full), offset + min(HISTORY_READ_CHARS, max_chars))
        self.outputs.event("incident_history_turn_read", "planner", {"seq": seq, "range": [offset, end]})
        return {"kind": "历史轮次原文", "seq": seq, "text": full[offset:end], "range": [offset, end],
                "next": {"seq": seq, "offset": end} if end < len(full) else None}

    def retained_history(self, recent_rows):
        recent = {row["seq"] for row in recent_rows}
        older = [row for row in self.turn.history if row["seq"] not in recent]
        if not older:
            return None
        corrections, pending = [], {}
        for row in reversed(older):
            frame = row.get("frame") or {}
            read_entry = {"seq": row["seq"]}
            if frame.get("correction") and len(corrections) < 6:
                corrections.append({"scope": frame.get("scope"), "correction": frame["correction"],
                                    "user_excerpt": user_question(row["input"])[:180], "read_entry": read_entry})
            for item in row.get("pending", ()):
                if len(pending) < 6 and item not in pending:
                    pending[item] = {"item": item, "scope": frame.get("scope"), "read_entry": read_entry}
        return {"earliest_seq": older[0]["seq"], "latest_seq": older[-1]["seq"],
                "tool": "read_investigation_turn", "earlier_corrections": corrections,
                "pending_when_recorded": list(pending.values()),
                "lookup": [row["seq"] for row in older[-8:]]}

    def relevant_sources(self, task=None):
        task_text = str(task or self.question)
        matched = []
        for sid, source in self.outputs.historical_sources.items():
            args = source.get("arguments") or {}
            endpoint = args.get("server")
            if task is not None and (not endpoint or endpoint not in task_text):
                continue
            matched.append({"source_id": sid, "origin": source["origin"], "observed_at": source.get("finished_at"),
                            "tool": source["tool_name"], "scope": args, "read_entry": {"source_id": sid, "pointer": ""}})
        return matched[-8:]

    def worker_projection(self, task):
        coverage = self.evaluate()
        result = {"historical_source_cards": self.relevant_sources(task)}
        if coverage:
            view = coverage.projection()
            servers = [path for path in view["only_query_servers"] if path in task]
            result["query_scope"] = {key: view[key] for key in ("dataset", "metric", "step_seconds", "client", "window")}
            result["query_scope"]["pending_servers"] = servers or view["only_query_servers"]
        return result

    def earlier_verified_samples(self):
        """Project a few relevant precise facts anew from authorized originals."""
        samples = {}
        for row in reversed(self.turn.history):
            for ref in row.get("evidence_refs", []):
                sid, pointer = ref["source_id"], ref["pointer"]
                if sid not in self.outputs.historical_sources or (sid, pointer) in samples:
                    continue
                if ref.get("purpose") not in {"peak", "peak_before", "minute", "previous_minute"}:
                    continue
                original = self.outputs.materials.original(sid, pointer)
                if isinstance(original, list) and len(original) == 2 and original[0] == ref["minute"] * 1000:
                    source = self.outputs.historical_sources[sid]
                    samples[sid, pointer] = {"path_scope": source["arguments"], "original": original,
                                             "source_id": sid, "origin": source["origin"], "pointer": pointer}
                if len(samples) >= 8:
                    return list(samples.values())
        return list(samples.values())

    def planner_projection(self, *, question_history=True):
        view = {"incident_id": self.turn.incident_id, "current_scope": self.frame}
        ready = self.evaluate()
        if ready:
            view["raw_coverage"] = ready.projection()
        elif self.outputs.historical_sources:
            view["earlier_verified_samples"] = self.earlier_verified_samples()
        view["historical_source_cards"] = self.relevant_sources()
        if question_history:
            recent = self.tail()[-4:]
            view["recent_user_and_delivered"] = [self.project_turn(row) for row in recent]
            view["retained_history"] = self.retained_history(recent)
            summary = self.next_summary or self.summary
            if summary:
                view["historical_summary_unverified"] = {
                    **summary, "sources": [sid for sid in summary["sources"] if sid in self.outputs.historical_sources],
                }
        return view

    def choose_compaction(self, planner, tail, before):
        con = planner.conversation
        original_capacity = con.capacity
        con.capacity = con.capacity or settings.CONTEXT_MAX_CHARS // 2
        try:
            full = con.messages + [HumanMessage(json.dumps(
                [self.project_turn(row) for row in tail], ensure_ascii=False))]
            if not con.needs_compaction(planner.owner.model, full):
                return None, []
            selected, messages = [], []
            for row in tail[:-1]:
                trial = [*selected, self.project_turn(row, full=True)]
                content = SUMMARY_PROMPT + json.dumps(
                    {"previous_summary": before.get("text"), "older_deliveries": trial}, ensure_ascii=False
                )
                candidate = [con.messages[0], HumanMessage(content)]
                if (len(content) > settings.CONTEXT_HARD_MAX_CHARS
                        or con.needs_compaction(planner.owner.model, candidate, definitions=[])):
                    break
                messages, selected = candidate, trial
            if not selected:
                self.outputs.event("incident_compaction_deferred", "system", {
                    "reason": "first_complete_turn_exceeds_input_budget", "first_uncompacted": tail[0]["seq"],
                })
            return messages, selected
        finally:
            con.capacity = original_capacity

    async def compact_if_needed(self, planner):
        tail = self.tail()
        if len(tail) < 2:
            return
        before = self.summary or {}
        messages, selected = self.choose_compaction(planner, tail, before)
        if not selected:
            return
        covered = selected[-1]["seq"]
        recent_start = tail[len(selected)]["seq"]
        self.outputs.event("incident_compaction_requested", "system", {
            "prior_boundary": before.get("covered_through"), "covered_if_successful": [row["seq"] for row in selected],
            "first_retained": recent_start,
        })
        try:
            response = await planner.request(tools=False, messages=messages, request_role="incident_compaction")
            summary = content_text(response.content).strip() if response else ""
            finish = (response.response_metadata or {}).get("finish_reason") if response else None
            if (not summary or len(summary) > min(SUMMARY_CHARS, len(messages[-1].content))
                    or calls_from(response) or finish in {"length", "content_filter"}):
                raise ValueError("Compaction did not return a bounded complete summary")
        except PhaseExpired:
            self.outputs.event("incident_compaction_failed", "system", {"reason": "budget"})
            return
        except Exception as exc:
            self.outputs.event("incident_compaction_failed", "system", {"reason": self.outputs.redact(str(exc))})
            if getattr(exc, "status_code", None) in (401, 403):
                raise
            return
        refs = sorted({sid for row in selected for sid in row["sources"]}
                      | {ref["source_id"] for row in selected for check in row["investigation_checks"]
                         for ref in check["originals"]}
                      | {sid for sid in before.get("sources", []) if sid in self.outputs.historical_sources})
        self.next_summary = {"text": self.outputs.redact(summary), "covered_through": covered,
                             "tail_start": recent_start, "sources": refs}
        self.outputs.event("incident_compaction_generated", "system", {
            "covered_through": covered, "tail_start": recent_start, "sources": refs,
        })

    def read_receipts(self, readiness):
        coverage = self.evaluate()
        if coverage is None or coverage.readiness is not readiness:
            return
        self.outputs.save("incident-evidence.json", coverage.projection() | {"conflicts": coverage.conflicts})
        for entry in coverage.reads:
            self.outputs.event("incident_original_read", "system", entry, source_id=entry["source_id"])

    def delivery(self, report):
        coverage = self.evaluate()
        frame = dict(self.frame)
        if coverage and any(ref["purpose"] in {"minute", "peak", "peak_before"} for ref in coverage.reads):
            frame["minute"] = coverage.frame_minute
        elif coverage and coverage.conflicts:
            # No conflicting sample becomes a delivered fact.
            frame["minute"] = self.frame.get("minute")
        pending = coverage.readiness.gaps if coverage else ["根因仍待查证"] if report.get("root_cause_status") == "unresolved" else []
        if self.clarify:
            pending = [self.clarify]
        refs = []
        for sid, source in self.outputs.sources.items():
            if source.get("status") != "ok" or not source.get("raw_path") or not configured_route(source):
                continue
            try:
                original = original_location(self.outputs.root, sid).read_bytes()
            except (OSError, ValueError):
                continue
            metadata = {key: source.get(key) for key in ("source_id", "tool_name", "status", "arguments", "mcp_source", "source_context", "finished_at")}
            refs.append({"source_id": sid, "metadata": metadata,
                         "sha256": hashlib.sha256(original).hexdigest(), "pointer": ""})
        checks = self.outputs.investigation_checks
        return {"frame": frame, "body": report["body"], "pending": pending, "sources": refs,
                "investigation_checks": checks,
                "evidence_refs": coverage.reads if coverage else [],
                "conflicts": coverage.conflicts if coverage else [], "archive": str(self.outputs.root.resolve())}
