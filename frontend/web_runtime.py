"""Browser transport for the standard RCAgent investigation graph."""

import asyncio
import json
import math
import re
import sqlite3
import uuid
from contextlib import closing
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

from workspace.archive_paths import resolve_archive_path

INCIDENT = re.compile(r"incident_[0-9a-f]{32}")
RUN = re.compile(r"run_[0-9a-f]{32}")
SOURCE = re.compile(r"source_[0-9a-f]{32}")
REQUEST_LIMIT = 128 * 1024
PREVIEW_LIMIT = 64 * 1024


class RequestError(Exception):
    def __init__(self, status, message):
        super().__init__(message)
        self.status = status


def title(question):
    one_line = " ".join(question.split())
    return one_line[:38] + ("…" if len(one_line) > 38 else "")


def source_entries(report):
    for item in report.get("sources", []):
        if item.get("status") == "ok" and item.get("raw_path"):
            yield item
    cited = set(SOURCE.findall(report.get("body") or ""))
    for item in report.get("historical_sources", []):
        if item.get("source_id") in cited:
            yield item


def source_card(item):
    arguments = item.get("arguments") or {}
    label = arguments.get("server") or item.get("tool_name") or "工具原文"
    return {
        "id": item["source_id"], "label": label, "tool": item.get("tool_name"),
        "origin_turn": (item.get("origin") or {}).get("seq"),
    }


def public_turn(question, result):
    report = result.get("final_report") or {}
    counts = report.get("execution_counts") or {}
    return {
        "run_id": result.get("run_id") or report.get("run_id"),
        "incident_id": result.get("incident_id") or report.get("incident_id"),
        "question": question,
        "status": report.get("execution_status") or result.get("execution_status"),
        "answer_status": report.get("answer_status") or "none",
        "body": report.get("body") or "",
        "limits": report.get("limitations") or [],
        "elapsed": report.get("elapsed_seconds"),
        "business_calls": counts.get("remote_business_calls"),
        "sources": [source_card(item) for item in source_entries(report)],
    }


def public_chart(raw):
    if not isinstance(raw, dict):
        return None
    data = (raw.get("structuredContent") or {}).get("data") or {}
    if not isinstance(data, dict):
        return None
    for chart in data.get("charts") or []:
        for series in chart.get("series") or []:
            points = [
                [p[0], p[1]] for p in (series.get("points") or [])
                if isinstance(p, list) and len(p) >= 2 and isinstance(p[0], (int, float))
                and math.isfinite(p[0]) and (p[1] is None or isinstance(p[1], (int, float)) and math.isfinite(p[1]))
            ]
            if any(p[1] is not None for p in points):
                return {
                    "metric": chart.get("metricKey") or "分钟曲线",
                    "unit": chart.get("unit") or "",
                    "points": points[-2000:],
                }
    return None


class History:
    def __init__(self, database, runs, owner):
        self.database = database
        self.runs = runs.resolve()
        self.owner = owner

    def rows(self, where="", args=(), *, include_delivery=True):
        if not self.database.is_file():
            return []
        with closing(sqlite3.connect(self.database.as_uri() + "?mode=ro", uri=True, timeout=5)) as db:
            db.row_factory = sqlite3.Row
            if not db.execute("SELECT 1 FROM sqlite_master WHERE name='incident_turns'").fetchone():
                return []
            columns = "incident_id, run_id, seq, input, status"
            if include_delivery:
                columns += ", delivery"
            return db.execute("SELECT " + columns + " FROM incident_turns WHERE owner=? " + where,
                              (self.owner, *args)).fetchall()

    def list(self):
        incidents = {}
        for row in self.rows("ORDER BY rowid", include_delivery=False):
            key = row["incident_id"]
            first = incidents.get(key)
            entry = {
                "id": key, "title": first["title"] if first else title(self.question(row)),
                "last_run_id": row["run_id"], "running": row["status"] == "running",
            }
            incidents.pop(key, None)
            incidents[key] = entry
        return list(reversed(incidents.values()))

    @staticmethod
    def question(row):
        return json.loads(row["input"]).get("incident_text", "")

    def turn(self, row):
        question = self.question(row)
        if row["delivery"]:
            return public_turn(question, json.loads(row["delivery"]))
        return {
            "run_id": row["run_id"], "incident_id": row["incident_id"], "question": question,
            "status": "interrupted", "answer_status": "none",
            "body": "这次运行未完成，可以在同一调查中重新提交。", "sources": [],
        }

    def get_incident(self, key, active):
        rows = self.rows("AND incident_id=? ORDER BY seq", (key,))
        if not rows:
            raise RequestError(404, "未找到当前配置下的调查。")
        return {
            "id": key, "title": title(self.question(rows[0])),
            "turns": [
                active[row["run_id"]].data() if row["run_id"] in active else self.turn(row)
                for row in rows
            ],
        }

    def find_run(self, key):
        rows = self.rows("AND run_id=?", (key,))
        if not rows:
            raise RequestError(404, "未找到当前配置下的运行。")
        return rows[0]

    def read_source(self, run_id, source_id):
        row = self.find_run(run_id)
        if not row["delivery"]:
            raise RequestError(404, "本轮尚无已归档的证据。")
        report = json.loads(row["delivery"]).get("final_report") or {}
        source = next((item for item in source_entries(report) if item.get("source_id") == source_id), None)
        if not source:
            raise RequestError(404, "此来源不属于本轮的证据。")
        origin = (source.get("origin") or {}).get("run_id") or run_id
        if not RUN.fullmatch(origin) or self.find_run(origin)["incident_id"] != row["incident_id"]:
            raise RequestError(404, "证据归属无法核对。")
        expected = self.runs / origin / "sources" / (source_id + ".json")
        try:
            path = resolve_archive_path(source["raw_path"])
            if path != expected or not path.is_file():
                raise ValueError("unexpected source path")
            with path.open(encoding="utf-8") as stream:
                preview = stream.read(PREVIEW_LIMIT + 1)
            truncated = len(preview) > PREVIEW_LIMIT
            chart = None if truncated else public_chart(json.loads(preview))
        except (OSError, ValueError, TypeError):
            raise RequestError(404, "无法读取这份原始回执。") from None
        return {**source_card(source), "preview": preview[:PREVIEW_LIMIT],
                "truncated": truncated, "chart": chart}


@dataclass
class Job:
    run_id: str
    question: str
    incident: str | None
    progress: list = field(default_factory=list)
    result: dict | None = None
    task: asyncio.Task | None = None
    stopping: bool = False

    def data(self):
        if self.result is not None:
            return {**self.result, "finished": True, "progress": self.progress}
        return {
            "run_id": self.run_id, "incident_id": self.incident, "question": self.question,
            "status": "stopping" if self.stopping else "running", "finished": False,
            "sources": [], "progress": self.progress,
        }


class Investigations:
    def __init__(self, graph, cancel, history, model):
        self.graph = graph
        self.cancel = cancel
        self.history = history
        self.model = model
        self.jobs = {}
        self.closing = False

    def submit(self, request):
        if self.closing:
            raise RequestError(503, "RCAgent 正在停止。")
        question = request.get("question")
        incident = request.get("incident_id")
        if not isinstance(question, str) or not question.strip():
            raise RequestError(400, "请输入调查问题。")
        if incident is not None and (not isinstance(incident, str) or not INCIDENT.fullmatch(incident)):
            raise RequestError(400, "调查编号无效。")
        if incident and any(job.incident == incident and job.result is None for job in self.jobs.values()):
            raise RequestError(409, "这项调查已有一轮正在执行。")
        job = Job("run_" + uuid.uuid4().hex, question.strip(), incident)
        self.jobs[job.run_id] = job
        job.task = asyncio.create_task(self.run(job))
        return job.data()

    async def run(self, job):
        state = {
            "incident_text": job.question, "run_id": job.run_id,
            "message_id": "message_" + job.run_id.removeprefix("run_"),
            "output_directory": str(self.history.runs / job.run_id),
        }
        if job.incident:
            state["incident_id"] = job.incident
        final = {}
        try:
            async for mode, update in self.graph.astream(state, stream_mode=["values", "custom"]):
                if mode == "values":
                    final = update
                    continue
                job.incident = update.get("incident_id") or job.incident
                if update.get("event") == "verified_finding" and update.get("text"):
                    job.progress[:] = [update["text"]]
            job.result = public_turn(job.question, final)
        except Exception as exc:
            # The backend archives its detailed diagnostics. Return only a failure class here.
            print(f"{job.run_id}: {type(exc).__name__}", flush=True)
            job.result = {
                "run_id": job.run_id, "incident_id": job.incident, "question": job.question,
                "answer_status": "none", "status": "execution_error", "sources": [],
                "body": "调查执行异常。请检查启动窗口和本轮运行归档后重试。",
            }
        for key in list(self.jobs)[:-64]:
            if self.jobs[key].result is not None:
                self.jobs.pop(key)

    async def stop(self, key):
        job = self.jobs.get(key)
        if job is None or job.result is not None:
            raise RequestError(409, "该运行已结束。")
        if not job.stopping:
            job.stopping = True
            asyncio.create_task(self.signal_stop(job))
        return job.data()

    async def signal_stop(self, job):
        while not job.task.done() and not self.cancel(job.run_id):
            await asyncio.sleep(0.05)

    async def close(self):
        self.closing = True
        active = [job for job in self.jobs.values() if not job.task.done()]
        await asyncio.gather(*(self.signal_stop(job) for job in active))
        await asyncio.gather(*(job.task for job in active), return_exceptions=True)

    async def request(self, method, path, payload):
        parts = path.strip("/").split("/")
        if method == "GET" and path == "/api/health":
            return {"service": "rcagent-web", "ready": True, "model": self.model}
        if method == "GET" and path == "/api/incidents":
            return await asyncio.to_thread(self.history.list)
        if method == "GET" and len(parts) == 3 and parts[:2] == ["api", "incidents"] and INCIDENT.fullmatch(parts[2]):
            return await asyncio.to_thread(self.history.get_incident, parts[2], dict(self.jobs))
        if method == "POST" and path == "/api/runs":
            return self.submit(payload)
        if len(parts) >= 3 and parts[:2] == ["api", "runs"] and RUN.fullmatch(parts[2]):
            key = parts[2]
            if method == "GET" and len(parts) == 3:
                job = self.jobs.get(key)
                if job:
                    return job.data()
                row = await asyncio.to_thread(self.history.find_run, key)
                return {**self.history.turn(row), "finished": True}
            if method == "POST" and parts[3:] == ["cancel"]:
                return await self.stop(key)
            if method == "GET" and len(parts) == 5 and parts[3] == "sources" and SOURCE.fullmatch(parts[4]):
                return await asyncio.to_thread(self.history.read_source, key, parts[4])
        raise RequestError(404, "请求的页面或记录不存在。")


class WebServer(ThreadingHTTPServer):
    def __init__(self, port, page, app):
        super().__init__(("127.0.0.1", port), WebHandler)
        self.origin = f"http://127.0.0.1:{self.server_port}"
        self.page = page
        self.app = app
        self.loop = asyncio.get_running_loop()


class WebHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.handle_request("GET")

    def do_POST(self):
        self.handle_request("POST")

    def log_message(self, *args):
        pass

    def send_data(self, status, data, content_type):
        self.send_response(status)
        self.send_header("Content-Type", content_type + "; charset=utf-8")
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("X-Frame-Options", "DENY")
        self.send_header("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'")
        self.end_headers()
        self.wfile.write(data)

    def send_json(self, status, value):
        self.send_data(status, json.dumps(value, ensure_ascii=False).encode("utf-8"), "application/json")

    def read_request(self):
        if self.headers.get("Origin") != self.server.origin:
            raise RequestError(403, "请从 RCAgent 本地页面提交请求。")
        if self.headers.get_content_type() != "application/json":
            raise RequestError(415, "请求正文必须是 JSON。")
        try:
            size = int(self.headers.get("Content-Length", "0"))
            if not 0 < size <= REQUEST_LIMIT:
                raise RequestError(413, "请求正文为空或过大。")
            payload = json.loads(self.rfile.read(size))
            if not isinstance(payload, dict):
                raise ValueError("invalid shape")
            return payload
        except (ValueError, UnicodeError):
            raise RequestError(400, "无法读取请求正文。") from None

    def handle_request(self, method):
        try:
            expected_host = urlsplit(self.server.origin).netloc
            if self.headers.get("Host") != expected_host:
                raise RequestError(403, "请通过本机启动地址访问 RCAgent。")
            path = urlsplit(self.path).path
            if path == "/" and method == "GET":
                self.send_data(200, self.server.page.read_bytes(), "text/html")
                return
            payload = self.read_request() if method == "POST" else None
            task = asyncio.run_coroutine_threadsafe(self.server.app.request(method, path, payload), self.server.loop)
            response = task.result(timeout=15)
            self.send_json(202 if method == "POST" and path == "/api/runs" else 200, response)
        except RequestError as exc:
            self.send_json(exc.status, {"error": str(exc)})
        except (BrokenPipeError, ConnectionResetError):
            pass
        except Exception as exc:
            print(f"Web request failed: {type(exc).__name__}", flush=True)
            self.send_json(500, {"error": "RCAgent 本地服务暂时无法处理该请求。"})
