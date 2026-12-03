"""Run the normal CLI and summarize transport, evidence, and output independently."""

import asyncio
import json
import shutil
import sys
import time
from collections import Counter
from pathlib import Path

from .preflight import matching, mcp_series
from .processes import logged_process, redacted
from .settings import read_json, save_json, stamp


def optional_json(path):
    if path.is_file():
        try:
            return read_json(path)
        except (OSError, ValueError):
            pass
    return None


def events_in(path):
    if path.is_file():
        with path.open(encoding="utf-8") as source:
            for line in source:
                try:
                    yield json.loads(line)
                except ValueError:
                    continue


def first_time(events, kind, payload_clock=False):
    for event in events:
        if event.get("type") == kind:
            exact = (event.get("payload") or {}).get("elapsed_seconds") if payload_clock else None
            return exact if exact is not None else event.get("elapsed_seconds")
    return None


def latest_reference_evidence(graph, events, window, ref, expected):
    receipts = optional_json(graph / "sources.json") or []
    arrival = {e.get("source_id"): e.get("elapsed_seconds") for e in events if e.get("type") == "tool_result"}
    evidence = {}
    for label, server in ref["servers"].items():
        for receipt in receipts:
            source_id = receipt.get("source_id")
            args = receipt.get("arguments") or {}
            if (
                receipt.get("tool_name") != "insights_metric_history" or receipt.get("status") != "ok"
                or args.get("client") != ref["client"] or args.get("server") != server
                or arrival.get(source_id) is None
            ):
                continue
            raw = optional_json(graph / "sources" / Path(receipt["raw_path"]).name) or {}
            data = (raw.get("structuredContent") or {}).get("data") or {}
            if matching(mcp_series(data, window, ref, server), expected[label]):
                at = arrival[source_id]
                if label not in evidence or at < evidence[label]["received_seconds"]:
                    evidence[label] = {"source_id": source_id, "received_seconds": at}
    if len(evidence) != len(expected):
        return evidence, None
    return evidence, max(record["received_seconds"] for record in evidence.values())


def observe(graph, window, ref, reference):
    events = list(events_in(graph / "events.jsonl"))
    if not events:
        return {}
    attempts = [event for event in events if event.get("type") == "model_started"]
    sends = [event for event in events if event.get("type") == "model_send_started"]
    acquired = sum(event.get("type") == "model_slot_acquired" for event in events)
    # PRD46 lacks the send event. If all queued attempts acquired a slot, their IDs are known.
    sent = sends or (attempts if acquired == len(attempts) else [])
    responses = [event for event in events if event.get("type") == "model_response"]
    unique = {(event.get("role"), event.get("model_round_id")) for event in sent if event.get("model_round_id")}
    usage = optional_json(graph / "usage.json")
    receipts, required = latest_reference_evidence(graph, events, window, ref, reference)
    return {
        "first_verified_progress_seconds": first_time(events, "verified_finding", True),
        "first_business_value_seconds": first_time(events, "first_business_value"),
        "last_required_evidence_seconds": required,
        "scoring_reference_sources": receipts,
        "generation_started_seconds": first_time(events, "closeout_started", True),
        "model_rounds_sent": len(unique) if unique else None,
        "model_rounds_by_role": dict(Counter(role for role, _ in unique)),
        "transport_attempts": len(attempts),
        "attempts_past_model_slot": len(sends) if sends else acquired,
        "model_responses": len(responses),
        "model_responses_with_usage": len(usage) if isinstance(usage, list) else None,
        "remote_mcp_calls": sum(event.get("type") == "mcp_call_started" for event in events),
        "local_source_reads": sum(
            event.get("type") == "tool_started" and (event.get("payload") or {}).get("tool") == "read_material"
            for event in events
        ),
    }


async def run_case(batch, case, version, product, manifest, env, window, reference):
    name = f"{case}-{version}"
    folder = batch / name
    folder.mkdir()
    input_path = folder / "input.json"
    shutil.copyfile(batch / "inputs" / f"{case}.json", input_path)
    graph = folder / "graph"
    secrets = [env.get(key) for key in ("RCAGENT_LLM_API_KEY", "RCAGENT_BUSINESS_MCP_TOKEN", "RCAGENT_NATIVE_MCP_TOKEN")]
    began = time.monotonic()
    output = {"case": case, "version": version, "started_at": stamp()}
    first_cli_progress = None

    def on_line(line):
        nonlocal first_cli_progress
        if not line.startswith("{"):
            return
        try:
            update = json.loads(line)
        except ValueError:
            return
        if update.get("runtime") != "rcagent" or not update.get("event"):
            return
        if first_cli_progress is None:
            first_cli_progress = time.monotonic() - began
        if update["event"] == "verified_finding" and update.get("text"):
            print(f"{name} 已核实 {update['text']}", flush=True)
            if update.get("next_checks"):
                print(f"{name} 仍在查 {'、'.join(update['next_checks'][:2])}", flush=True)

    print(f"{name} 开始", flush=True)
    code, problem = None, None
    try:
        async with logged_process(
            [sys.executable, "-B", "-m", "local_testing.run_investigation", graph, input_path],
            folder / "console.log", env=env, values=secrets, cwd=product, on_line=on_line,
        ) as process:
            try:
                code = await asyncio.wait_for(process.wait(), manifest["budgets"]["cli_process_timeout"])
            except TimeoutError:
                code, problem = 124, "CLI 进程达到有限等待时限"
    except asyncio.CancelledError:
        code, problem = 130, "用户取消，已保留现场"
        raise
    except Exception as exc:
        problem = redacted(f"{type(exc).__name__}: {exc}", secrets)
    finally:
        process_seconds = time.monotonic() - began
        report = optional_json(graph / "result.json") or {}
        if report.get("body"):
            (folder / "body.md").write_text(redacted(report["body"], secrets), encoding="utf-8")
        receipt = optional_json(graph / "response-completed.json") or {}
        elapsed = receipt.get("elapsed_seconds")
        status = "completed" if code == 0 and elapsed is not None else "cancelled" if code == 130 else "failed"
        observed = {}
        try:
            observed = observe(graph, window, manifest["reference"], reference)
        except (KeyError, TypeError, ValueError, OSError) as exc:
            output["observation_error"] = redacted(f"{type(exc).__name__}: {exc}", secrets)
        output.update(
            status=status, exit_code=code, error=problem, finished_at=stamp(),
            process_seconds=process_seconds, first_visible_progress_process_seconds=first_cli_progress,
            cli_seconds=elapsed, within_300=elapsed <= manifest["budgets"]["delivery"] if elapsed is not None else None,
            within_150=elapsed <= manifest["budgets"]["observe"] if elapsed is not None else None,
            answer_status=report.get("answer_status"), answer_source=report.get("answer_source"),
            execution_status=report.get("execution_status"), stop_reason=report.get("stop_reason"),
            generation_first_text_seconds=(report.get("execution_counts") or {}).get("closeout_first_text_seconds"),
            limitations=report.get("limitations"), score_status="待逐项人工核对",
            body_file=str(folder / "body.md") if (folder / "body.md").is_file() else None,
            execution_counts=report.get("execution_counts"), **observed,
        )
        save_json(folder / "run.json", output)
    print(f"{name} {output['status']}  {output['cli_seconds']} s（CLI）", flush=True)
    return output
