"""Fixed PRD53 user inputs and common evidence collection for replay and HTTP."""

import asyncio
import json
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
BEIJING = timezone(timedelta(hours=8))
CLIENT = "k8s-10-44-56-107"
FRONTEND = "frontend"
OPERATOR = "clickhouse-operator-altinity-clickhouse-operator-metrics"
HISTORY = "insights_metric_history"
METRIC = "server_response_time"
WINDOW = {"start": 1795479360, "end": 1795482960}
SWITCH_WINDOW = {"start": WINDOW["end"] + 60, "end": WINDOW["end"] + 3600}

QUESTIONS = (
    "查这一小时从该客户端到 frontend 的普通响应时延分钟曲线。峰值是哪一分钟，是多少？",
    "峰值前一分钟呢？",
    f"还是刚才这一小时，补一下到 {OPERATOR} 的分钟曲线。刚说的那一分钟它是多少？",
    "我想比的是 frontend 达峰当分钟。两条路径各是多少，operator 比上一分钟升了还是降了？",
)


def stamp():
    return datetime.now(BEIJING).isoformat()


def read(path, default=None):
    if not path.is_file():
        return default
    return json.loads(path.read_text(encoding="utf-8-sig"))


def save(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def input_for(index, incident_id=None):
    data = {"incident_text": QUESTIONS[index]}
    if index == 0:
        data.update(target_resource=CLIENT, query_window=WINDOW)
    else:
        data["incident_id"] = incident_id
    return data


def events_at(graph):
    path = graph / "events.jsonl"
    if not path.is_file():
        return []
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line]


def collect(folder, *, code, seconds, started_at, command, timeout=False):
    graph = folder / "graph"
    result = read(graph / "result.json") or read(graph / "return-receipt.json", {})
    evidence = read(graph / "incident-evidence.json", {})
    memory = read(graph / "incident-memory.json", {})
    completed = read(graph / "response-completed.json", {})
    events = events_at(graph)
    actual = [item for item in events if item["type"] == "mcp_call_started"]
    joins = {item.get("call_id"): item for item in events if item["type"] == "tool_result"}
    outgoing = [
        {"tool": item["payload"]["tool"], "call_id": item["call_id"], "seconds": item["elapsed_seconds"],
         "source_id": joins.get(item["call_id"], {}).get("source_id"),
         "result": joins.get(item["call_id"], {}).get("payload")}
        for item in actual
    ]
    turns = [item for item in events if item["type"] == "model_send_started"]
    by_role = {}
    for item in {item["model_round_id"]: item for item in turns}.values():
        role = item["role"]
        by_role[role] = by_role.get(role, 0) + 1
    restored = next((item["payload"] for item in events if item["type"] == "incident_restored"), {})
    first = {}
    ready = next((item for item in events if item["type"] == "result_ready"), None)
    offset = ready["payload"]["elapsed_seconds"] - ready["elapsed_seconds"] if ready else 0
    for k in ("first_business_value", "verified_finding", "required_evidence_received", "closeout_started", "closeout_finished", "result_ready"):
        event = next((item for item in events if item["type"] == k), None)
        if event:
            first[k] = event["payload"].get("elapsed_seconds", event["elapsed_seconds"] + offset)
    counts = result.get("execution_counts", {})
    record = {
        "input": read(folder / "user-input.json"), "launch": command, "started_at": started_at,
        "finished_at": stamp(), "exit_code": code, "timed_out": timeout, "process_seconds": seconds,
        "cli_seconds": completed.get("elapsed_seconds"), "within_300_seconds": completed.get("within_300_seconds"),
        "within_150_seconds": completed["elapsed_seconds"] <= 150 if completed else None,
        "identity": {k: result.get(k) for k in ("incident_id", "message_id", "run_id", "turn_seq")},
        "answer_status": result.get("answer_status"), "execution_status": result.get("execution_status"),
        "answer_source": result.get("answer_source"), "body_producer": result.get("body_producer"),
        "delivery_status": result.get("delivery_status"), "body": result.get("body"),
        "stop_reasons": result.get("stop_reasons"), "limitations": result.get("limitations"),
        "outgoing": outgoing, "formal_business_calls": counts.get("remote_business_calls", 0),
        "model_rounds_sent": len({item["model_round_id"] for item in turns}), "rounds_by_role": by_role,
        "transport_attempts_sent": len(turns), "responses_with_visible_usage": sum(item["type"] == "usage" for item in events),
        "usage_if_available": result.get("usage_if_available") or "unknown",
        "local_read_material_tool_calls": counts.get("read_calls", 0),
        "notable_elapsed_seconds": first, "closeout_first_text_seconds": counts.get("closeout_first_text_seconds"),
        "timeline_origin": "run_budget_started" if ready else "graph_archive_started",
        "raw_reads": evidence.get("origins", []), "conflicts": evidence.get("conflicts", []),
        "comparison_reads": [item["payload"] for item in events if item["type"] == "investigation_original_read"],
        "refs_saved": memory.get("sources", []), "pending": memory.get("pending", []),
        "investigation_checks": memory.get("investigation_checks", []),
        "model_draft": (graph / "closeout-model.md").read_text(encoding="utf-8") if (graph / "closeout-model.md").is_file() else None,
        "catalog_calls": sum(item["tool"] == "insights_catalog" for item in outgoing),
        "summary_saved": memory.get("summary_generated"), "restored": restored,
        "paths": {k: str(graph / name) for k, name in {
            "graph": ".", "report": "report.md", "result": "result.json", "events": "events.jsonl",
            "public_model_material": "requests", "evidence": "incident-evidence.json", "delivery": "incident-memory.json",
            "model_draft": "closeout-model.md", "closeout_material": "closeout-material.json",
            "checks": "investigation-checks.json",
        }.items() if (graph / name).exists()},
    }
    save(folder / "observation.json", record)
    return record


async def execute_turn(folder, state, env, *, replay=None, replay_module="local_testing.replay_multiturn", timeout=330):
    folder.mkdir(parents=True, exist_ok=False)
    input_path = folder / "user-input.json"
    save(input_path, state)
    module = replay_module if replay else "local_testing.run_investigation"
    command = [sys.executable, "-X", "utf8", "-B", "-u", "-m", module, str(folder / "graph"), str(input_path)]
    if replay:
        command += ["--child", replay]
    script_env = {**env, "PYTHONIOENCODING": "utf-8"}
    began = time.monotonic()
    started_at = stamp()
    timed_out = False
    secrets = [env.get(name, "").encode() for name in ("RCAGENT_LLM_API_KEY", "RCAGENT_BUSINESS_MCP_TOKEN", "RCAGENT_NATIVE_MCP_TOKEN")]

    async def archive_stream(stream, destination):
        async for line in stream:
            for secret in secrets:
                if secret:
                    line = line.replace(secret, b"[REDACTED]")
            destination.write(line)
            destination.flush()

    with (folder / "stdout.log").open("wb") as stdout, (folder / "stderr.log").open("wb") as stderr:
        process = await asyncio.create_subprocess_exec(*command, env=script_env, cwd=ROOT,
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE, limit=2 * 1024 * 1024)
        save(folder / "process.json", {"pid": process.pid, "started_at": started_at, "command": command})
        drains = asyncio.gather(archive_stream(process.stdout, stdout), archive_stream(process.stderr, stderr))
        try:
            async with asyncio.timeout(timeout):
                await process.wait()
        except TimeoutError:
            timed_out = True
            process.kill()
            await process.wait()
        except asyncio.CancelledError:
            process.kill()
            await process.wait()
            raise
        finally:
            await drains
    return collect(folder, code=process.returncode, seconds=time.monotonic()-began,
                   started_at=started_at, command=command, timeout=timed_out)


def expected_answers(front, operator):
    peak = max(front, key=front.get)
    before = peak - 60
    if operator[peak] > operator[before]:
        direction = "上升"
    else:
        direction = "下降" if operator[peak] < operator[before] else "持平"
    def clock(point):
        return datetime.fromtimestamp(point, BEIJING).strftime("%H:%M")
    return [
        [clock(peak), front[peak]], [clock(before), front[before]],
        [clock(before), operator[before]], [clock(peak), front[peak], operator[peak], operator[before], direction],
    ]


def answer_has(body, values):
    normalized = (body or "").replace(",", "").replace("，", "")
    return all(str(value) in normalized for value in values)


def score_main(runs, expected):
    first = runs[0] if runs else {}
    first_source = next((item["source_id"] for item in first.get("outgoing", []) if item["tool"] == HISTORY), None)
    scores = []
    for index, run in enumerate(runs):
        body = run["body"] or ""
        from_prior = [ref["source_id"] for ref in run["raw_reads"] if ref["historical"]]
        history_servers = [ref["metadata"]["arguments"].get("server") for ref in run["refs_saved"]
                           if ref["metadata"]["tool_name"] == HISTORY]
        expected_servers = [[FRONTEND], [], [OPERATOR], []][index]
        checks = {
            "completed": run["exit_code"] == 0 and run["answer_status"] == "completed" and not run["timed_out"],
            "scope": run["identity"]["incident_id"] == first["identity"]["incident_id"]
                     and run["identity"]["turn_seq"] == index + 1,
            "value_and_minute": answer_has(body, expected[index]) and "µs" in body,
            "business_calls": run["formal_business_calls"] == len(expected_servers) and history_servers == expected_servers,
            "under_delivery_limit": run["within_300_seconds"] is True,
        }
        if index in (1, 3):
            checks["original_frontend"] = first_source in from_prior and first_source in body
        if index == 3:
            checks["two_prior_sources"] = len(set(from_prior)) == 2
        scores.append({"turn": index + 1, "passed": all(checks.values()), "checks": checks})
    return scores
