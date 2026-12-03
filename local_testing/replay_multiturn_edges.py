"""Targeted replay for compacted dialogue and a contained absolute window."""

import argparse
import asyncio
import json
import os
import shutil
import subprocess
import sys
from uuid import uuid4
from pathlib import Path

from agents.investigation_session import InvestigationSession
from workspace.incident_turns import TurnRepository, access_scope

from .multiturn_cases import BEIJING, FRONTEND, ROOT, collect, execute_turn, input_for, read, save, stamp
from .replay_multiturn import BACKEND, NARROW_PEAK_WINDOW, NARROW_WINDOW, ROUTE, ReplayMcp, archived, points
from .run_investigation import run
from .tests.test_core_investigation import ScriptedModel, reply


CORRECTION = "更正：后续归因报告应保留客户端到 frontend 的方向，并单列尚待核对的对照。"
OLD_SUMMARY = "第一轮确认客户端测试边界，之前尚无监控原值。"
QUESTION = "继续调查原因，并说明现阶段还需要哪条反证。"
NARROW = "把窗口缩为北京时间2026年11月24日 08:59–09:01。frontend 在 09:00 的普通响应时延是多少？"
NARROW_SAME_DAY = "把窗口缩为北京时间 08:59–09:01，问 frontend 在 09:00 的值。"
NARROW_PEAK = "把窗口缩为北京时间 08:59–09:00，frontend 达峰当分钟是多少？"


async def narrow_variant(source, archive, question, label):
    incident_id = read(source / "summary.json")["runs"][0]["identity"]["incident_id"]
    workspace = archive / "workspace"
    workspace.mkdir(parents=True, exist_ok=False)
    shutil.copyfile(source / "workspace/workspace.sqlite3", workspace / "workspace.sqlite3")
    return await execute_turn(archive / "run", {"incident_id": incident_id, "incident_text": question},
                              environment(workspace), replay=label)


def expected_narrow(observation, window, *, peak=False):
    from datetime import datetime
    samples = {t // 1000: v for t, v in points(archived(FRONTEND)) if window["start"] <= t // 1000 <= window["end"]}
    expected_minute = max(samples, key=samples.get) if peak else NARROW_PEAK_WINDOW["end"]
    expected_clock = datetime.fromtimestamp(expected_minute, BEIJING).strftime("%H:%M")
    body = (observation["body"] or "").replace(",", "")
    return (observation["answer_status"] == "completed" and expected_clock in body
            and str(samples[expected_minute]) in body and observation["formal_business_calls"] == 0
            and any(ref["historical"] and ref["calculation_window"] == window for ref in observation["raw_reads"]))


async def narrow_recheck(source, archive):
    variants = {
        "same_day": (NARROW_SAME_DAY, "narrow", NARROW_WINDOW, False),
        "peak_in_new_window": (NARROW_PEAK, "narrow-peak", NARROW_PEAK_WINDOW, True),
    }
    runs = {}
    for name, (question, label, window, peak) in variants.items():
        run = await narrow_variant(source, archive / name, question, label)
        runs[name] = {"passed": expected_narrow(run, window, peak=peak), "run": run}
        print(f"{name} {runs[name]['passed']}，{run['formal_business_calls']} 次，{run['body']}", flush=True)
    passed = all(entry["passed"] for entry in runs.values())
    save(archive / "summary.json", {"status": "passed" if passed else "failed", "runs": runs})
    return passed


def environment(root):
    return {**os.environ, "RCAGENT_WORKSPACE_ROOT": str(root), "RCAGENT_MCP_PROFILE": "business",
            "RCAGENT_BUSINESS_MCP_URL": ROUTE, "RCAGENT_BUSINESS_BACKEND_URL": BACKEND,
            "RCAGENT_BUSINESS_MCP_TOKEN": "", "RCAGENT_NATIVE_TRACE_REQUESTS": "true",
            "RCAGENT_MODEL_CONTEXT_TOKENS": "0", "RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS": "0"}


async def seed(root):
    repo = TurnRepository(root, owner=access_scope())
    incident = None
    for seq in range(1, 9):
        text = CORRECTION if seq == 2 else f"追问第 {seq} 轮的反证。"
        body = "等待一条独立反证。" + ("来自较长的阶段底稿。" * 1200 if seq >= 4 else "")
        state = {"incident_text": text, **({"incident_id": incident} if incident else {})}
        turn = await repo.admit(state)
        incident = turn.incident_id
        frame = {"scope": {"query_window": None}}
        if seq == 2:
            frame["correction"] = {"anchor": FRONTEND, "previous_minute": None}
        summary = {"text": OLD_SUMMARY, "covered_through": 1, "tail_start": 2, "sources": []} if seq == 2 else None
        if not await repo.deliver(turn, {"body": body}, {"body": body, "frame": frame, "sources": [],
                                  "pending": ["对照反证待核对"]}, summary):
            raise RuntimeError("Fixture admission expired")
    return incident


def model_script(mode):
    def compact(messages, tools):
        assert not tools and "压缩旧轮次" in messages[-1].content
        if mode == "failed-summary":
            return reply("不完整的摘要").model_copy(update={"response_metadata": {"finish_reason": "length"}})
        return reply("记录中存在阶段结果，仍需要一条独立反证。")

    def stop(_messages, tools):
        assert "close_investigation" in [item["function"]["name"] for item in tools]
        return reply(call=("close-edge", "close_investigation", {"reason": "片段只有已有的调查记录，反证仍待查"}))

    def first_planner(messages, tools):
        names = [item["function"]["name"] for item in tools]
        if "read_investigation_turn" in names:
            return reply(call=("read-turn-two", "read_investigation_turn", {"seq": 2}))
        return stop(messages, tools)

    def after_read(messages, tools):
        latest = [message for message in messages if getattr(message, "name", None) == "read_investigation_turn"]
        if latest:
            assert CORRECTION in latest[-1].content, latest[-1].content
            return stop(messages, tools)
        return final(messages, tools)

    def final(_messages, tools):
        assert not tools
        return reply("现有记录仍缺一条独立反证；待核对对照路径后才能继续归因。")

    return [*([compact] if mode != "restore-old" else []), first_planner, after_read, final]


async def child(output, input_path, mode):
    def runtime(outputs, **kwargs):
        native = ReplayMcp(outputs, mode, kwargs["cancellation"])
        return InvestigationSession(outputs, model=ScriptedModel(model_script(mode)), native=native, **kwargs)
    return await run(output, input_path, runtime_factory=runtime)


def invoke(folder, state, mode, env):
    import time
    folder.mkdir(parents=True)
    save(folder / "user-input.json", state)
    command = [sys.executable, "-X", "utf8", "-B", "-u", "-m", "local_testing.replay_multiturn_edges",
               str(folder / "graph"), str(folder / "user-input.json"), "--child", mode]
    started, beginning = stamp(), time.monotonic()
    with (folder / "stdout.log").open("wb") as stdout, (folder / "stderr.log").open("wb") as stderr:
        result = subprocess.run(command, env=env, stdout=stdout, stderr=stderr, timeout=30, cwd=ROOT)
    return collect(folder, code=result.returncode, seconds=time.monotonic() - beginning,
                   started_at=started, command=command)


def compaction_input(folder):
    requests = [read(item) for item in (folder / "graph/requests").glob("*.json")]
    summary = next((str(message["data"]["content"]) for request in requests for message in request["messages"]
                    if str(message["data"]["content"]).startswith("压缩旧轮次")), "")
    return summary, requests


async def suite(source, archive):
    archive.mkdir(parents=True)
    original = read(source / "summary.json")
    existing_id = original["runs"][0]["identity"]["incident_id"]
    narrow_workspace = archive / "narrow-workspace"
    narrow_workspace.mkdir()
    shutil.copyfile(source / "workspace/workspace.sqlite3", narrow_workspace / "workspace.sqlite3")
    narrow = await execute_turn(archive / "narrow", {"incident_id": existing_id, "incident_text": NARROW},
                                environment(narrow_workspace), replay="narrow")
    seed_root = archive / "seed"
    seed_env = environment(seed_root)
    key_names = [key for key in seed_env if key.startswith("RCAGENT_")]
    before = {key: os.environ.get(key) for key in key_names}
    os.environ.update({key: seed_env[key] for key in key_names})
    try:
        incident = await seed(seed_root)
    finally:
        for key, value in before.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value
    branches = {}
    for mode in ("long-compact", "failed-summary"):
        branch = archive / f"{mode}-workspace"
        branch.mkdir()
        shutil.copyfile(seed_root / "workspace.sqlite3", branch / "workspace.sqlite3")
        env = {**environment(branch), "RCAGENT_MODEL_CONTEXT_TOKENS": "3000"}
        branches[mode] = invoke(archive / mode, {"incident_id": incident, "incident_text": QUESTION}, mode, env)
    branches["restore-old"] = invoke(archive / "restore-old", {"incident_id": incident, "incident_text": QUESTION},
                                     "restore-old", environment(archive / "failed-summary-workspace"))
    compacted, requests = compaction_input(archive / "long-compact")
    try:
        section = json.loads(compacted.split("\n", 1)[1])
    except (IndexError, ValueError):
        section = {}
    processed = [row["seq"] for row in section.get("older_deliveries", [])]
    boundary = branches["long-compact"]["summary_saved"] or {}
    checks = {
        "narrow_old_original_zero_calls": narrow["answer_status"] == "completed" and "13,297.3" in (narrow["body"] or "")
            and narrow["formal_business_calls"] == 0 and any(ref["historical"] for ref in narrow["raw_reads"])
            and narrow["restored"]["resolved_scope"]["scope"]["query_window"] == NARROW_WINDOW,
        "previous_summary_and_full_corrected_turn_were_sent": section.get("previous_summary") == OLD_SUMMARY
            and CORRECTION in compacted and processed and processed[0] == 2,
        "only_processed_consecutive_turns_covered": bool(processed and processed == list(range(2, processed[-1] + 1))
            and boundary.get("covered_through") == processed[-1] and boundary.get("tail_start") == processed[-1] + 1),
        "correction_remains_readable_after_projection": any("历史轮次" in str(request["messages"]) and
            CORRECTION in str(request["messages"]) and "read-turn-two" in str(request["messages"]) for request in requests),
        "failed_summary_preserved_old_boundary": not branches["failed-summary"]["summary_saved"]
            and branches["restore-old"]["restored"]["covered_through"] == 1
            and branches["restore-old"]["restored"]["tail_start"] == 2,
    }
    summary = {"status": "passed" if all(checks.values()) else "failed", "checks": checks,
               "processed": processed, "compacted": boundary, "narrow": narrow, "compaction_runs": branches}
    save(archive / "summary.json", summary)
    print(json.dumps({"status": summary["status"], "checks": checks, "processed": processed,
                      "boundary": boundary, "narrow_calls": narrow["formal_business_calls"]}, ensure_ascii=False), flush=True)
    return all(checks.values())



async def replay_from_new_turn():
    archive = ROOT / "var/prd53-local" / f"edges-{uuid4().hex[:12]}"
    source = archive / "first-turn"
    run = await execute_turn(
        source / "turn-1", input_for(0), environment(source / "workspace"), replay="first",
    )
    if not run["identity"]["incident_id"] or run["answer_status"] != "completed":
        raise RuntimeError(f"Could not prepare the first turn for the edge replay: {source}")
    save(source / "summary.json", {"runs": [run]})
    print(f"边界回放归档 {archive / 'checks'}", flush=True)
    return await suite(source, archive / "checks")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("first", type=Path, nargs="?")
    parser.add_argument("second", type=Path, nargs="?")
    parser.add_argument("--child", choices=("long-compact", "failed-summary", "restore-old"))
    parser.add_argument("--narrow-only", action="store_true")
    args = parser.parse_args()
    if args.first and args.second:
        if args.child:
            passed = asyncio.run(child(args.first, args.second, args.child))
        else:
            runner = narrow_recheck if args.narrow_only else suite
            passed = asyncio.run(runner(args.first.resolve(), args.second.resolve()))
    elif args.first or args.second or args.child or args.narrow_only:
        parser.error("Provide both a source archive and a new output directory")
    else:
        passed = asyncio.run(replay_from_new_turn())
    raise SystemExit(0 if passed else 1)
