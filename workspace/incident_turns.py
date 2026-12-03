"""Admission, ordered turn history and fenced delivery in the workspace database."""

import hashlib
import json
import os
import re
import time
from dataclasses import dataclass, field

from config import settings

from .repository import Repository, new_id


LEASE_SECONDS = 30
HEARTBEAT_SECONDS = 8
INCIDENT_ID = re.compile(r"incident_[a-f0-9]{32}")
MESSAGE_ID = re.compile(r"[A-Za-z0-9_-]{1,128}")
UNAVAILABLE = "调查编号不存在，或当前配置没有读取权限。请核对编号及访问配置。"


def encode(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, default=str)


def digest(value):
    return hashlib.sha256(encode(value).encode("utf-8")).hexdigest()


def access_scope():
    """The current deployment's principal, route and access policy, without secrets on disk."""
    keys = (
        "RCAGENT_WORKSPACE_PRINCIPAL", "RCAGENT_MCP_PROFILE",
        "RCAGENT_BUSINESS_MCP_URL", "RCAGENT_BUSINESS_MCP_TOKEN",
        "RCAGENT_BUSINESS_BACKEND_URL", "RCAGENT_NATIVE_MCP_URL",
        "RCAGENT_NATIVE_MCP_TOKEN", "RCAGENT_V5_QUERIES_HTTP_URL",
    )
    return digest([sorted(settings.ALLOWED_NAMESPACES),
                   {key: os.getenv(key, "") for key in keys}])


def input_payload(state):
    fields = (
        "incident_text", "task", "app_summary", "target_cluster", "target_namespace",
        "target_resource", "query_window", "review_mode", "deadline",
    )
    return {key: state[key] for key in fields if key in state}


@dataclass
class Turn:
    incident_id: str
    message_id: str
    run_id: str
    seq: int
    status: str
    history: list = field(default_factory=list)
    summary: dict | None = None
    result: dict | None = None


class TurnRepository:
    def __init__(self, root, owner=None):
        self.repository = Repository(root)
        self.owner = owner or access_scope()

    async def admit(self, state):
        incident_id = state.get("incident_id")
        message_id = state.get("message_id") or new_id("message")
        payload = input_payload(state)
        if not isinstance(message_id, str) or not MESSAGE_ID.fullmatch(message_id):
            raise ValueError("message_id 仅支持字母、数字、下划线或短横线，最多 128 字符。")
        if incident_id is not None and (not isinstance(incident_id, str) or not INCIDENT_ID.fullmatch(incident_id)):
            raise ValueError(UNAVAILABLE)
        if not str(payload.get("incident_text") or payload.get("task") or payload.get("app_summary") or "").strip():
            raise ValueError("请输入自然语言调查问题。")
        if payload.get("review_mode", "program") not in {"program", "focused"}:
            raise ValueError("review_mode must be program or focused")
        self.check_namespace(payload.get("target_namespace"))
        await self.repository.initialize()
        return await self.repository.transact(
            lambda db: self._admit(db, incident_id, message_id, payload, state.get("run_id"))
        )

    @staticmethod
    def check_namespace(namespace):
        if namespace and "*" not in settings.ALLOWED_NAMESPACES and namespace not in settings.ALLOWED_NAMESPACES:
            raise ValueError(UNAVAILABLE)

    def _admit(self, db, incident_id, message_id, payload, requested_run):
        db.execute("""CREATE TABLE IF NOT EXISTS incident_turns (
            incident_id TEXT NOT NULL REFERENCES incidents(id), seq INTEGER NOT NULL,
            message_id TEXT NOT NULL, run_id TEXT NOT NULL UNIQUE, owner TEXT NOT NULL,
            request_hash TEXT NOT NULL, input TEXT NOT NULL, status TEXT NOT NULL,
            lease_until REAL NOT NULL, delivery TEXT, memory TEXT, summary TEXT,
            PRIMARY KEY (incident_id, seq), UNIQUE (incident_id, message_id))""")
        db.execute("""CREATE INDEX IF NOT EXISTS incident_first_message
            ON incident_turns(owner, message_id) WHERE seq=1""")
        if incident_id is None:
            first = db.execute("""SELECT incident_id FROM incident_turns
                WHERE owner=? AND message_id=? AND seq=1""", (self.owner, message_id)).fetchone()
            if first:
                incident_id = first["incident_id"]
            else:
                incident_id = new_id("incident")
                db.execute("INSERT INTO incidents (id, scope) VALUES (?,?)", (incident_id, self.owner))
        else:
            owner = db.execute("SELECT scope FROM incidents WHERE id=?", (incident_id,)).fetchone()
            if owner is None or owner["scope"] != self.owner:
                raise ValueError(UNAVAILABLE)

        now = time.time()
        db.execute("""UPDATE incident_turns SET status='interrupted' WHERE incident_id=?
            AND status='running' AND lease_until<=?""", (incident_id, now))
        rows = db.execute("SELECT * FROM incident_turns WHERE incident_id=? ORDER BY seq",
                          (incident_id,)).fetchall()
        request_hash = digest(payload)
        for row in rows:
            if row["message_id"] == message_id:
                if row["request_hash"] != request_hash:
                    raise ValueError("该 message_id 已对应另一条输入，请使用新的消息编号。")
                delivery = json.loads(row["delivery"]) if row["delivery"] else None
                return Turn(incident_id, message_id, row["run_id"], row["seq"], row["status"], result=delivery)
        if rows and rows[-1]["status"] == "running":
            active = rows[-1]
            return Turn(incident_id, active["message_id"], active["run_id"], active["seq"], "running")

        delivered = [row for row in rows if row["status"] == "delivered"]
        history = [
            {"seq": row["seq"], "message_id": row["message_id"], "run_id": row["run_id"],
             "input": json.loads(row["input"]), **json.loads(row["memory"] or "{}")}
            for row in delivered
        ]
        summary = next((json.loads(row["summary"]) for row in reversed(delivered) if row["summary"]), None)
        seq = rows[-1]["seq"] + 1 if rows else 1
        run_id = requested_run or new_id("run")
        if not isinstance(run_id, str) or not MESSAGE_ID.fullmatch(run_id):
            raise ValueError("无效运行编号。")
        if db.execute("SELECT 1 FROM incident_turns WHERE run_id=?", (run_id,)).fetchone():
            raise ValueError("运行编号已使用。")
        db.execute("""INSERT INTO incident_turns
            (incident_id, seq, message_id, run_id, owner, request_hash, input, status, lease_until)
            VALUES (?,?,?,?,?,?,?,'running',?)""",
                   (incident_id, seq, message_id, run_id, self.owner, request_hash,
                    encode(payload), now + LEASE_SECONDS))
        return Turn(incident_id, message_id, run_id, seq, "admitted", history, summary)

    async def heartbeat(self, turn):
        def renew(db):
            now = time.time()
            return db.execute("""UPDATE incident_turns SET lease_until=? WHERE incident_id=?
                AND seq=? AND run_id=? AND status='running' AND lease_until>?""",
                              (now + LEASE_SECONDS, turn.incident_id, turn.seq, turn.run_id, now)).rowcount == 1
        return await self.repository.transact(renew)

    async def deliver(self, turn, result, memory, summary):
        def finish(db):
            return db.execute("""UPDATE incident_turns SET status='delivered', delivery=?, memory=?, summary=?
                WHERE incident_id=? AND seq=? AND run_id=? AND status='running' AND lease_until>?""",
                              (encode(result), encode(memory), encode(summary) if summary else None,
                               turn.incident_id, turn.seq, turn.run_id, time.time())).rowcount == 1
        return await self.repository.transact(finish)

    async def interrupt(self, turn):
        await self.repository.transact(lambda db: db.execute("""UPDATE incident_turns SET status='interrupted'
            WHERE incident_id=? AND seq=? AND run_id=? AND status='running'""",
            (turn.incident_id, turn.seq, turn.run_id)))
