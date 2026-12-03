"""Run the normal RCAgent product graph from a natural-language JSON input."""
import argparse
import asyncio
import json
import time
import uuid
from pathlib import Path

from agents.investigation_budget import ENTRY_BUDGET, RunBudget
from config import settings
from graph import build_parent_graph
from workspace.archive_paths import resolve_archive_path


async def run_turn(output, state, *, runtime_factory=None, received=None):
    received = time.monotonic() if received is None else received
    output = Path(output)
    if output.exists():
        raise FileExistsError("Use a new output directory; earlier runs are retained")
    state = {**state, "output_directory": str(output.resolve())}
    token = ENTRY_BUDGET.set(RunBudget(state.get("deadline")))
    result = None
    try:
        async for mode, update in build_parent_graph(runtime_factory=runtime_factory).astream(state, stream_mode=["values", "custom"]):
            if mode == "custom":
                print(json.dumps(update, ensure_ascii=False), flush=True)
            else:
                result = update
    finally:
        ENTRY_BUDGET.reset(token)
    report = (result or {}).get("final_report", {})
    fields = ("incident_id", "message_id", "run_id", "conversation_id", "turn_seq", "execution_status",
              "answer_status", "evidence_status", "delivery_status", "elapsed_seconds")
    summary = {k: report.get(k) for k in fields if report.get(k) is not None}
    if (archive := (result or {}).get("workspace_root")):
        try:
            root = resolve_archive_path(archive)
        except OSError:
            root = Path(archive)
        summary["report_path"] = str(root / "report.md")
        summary["result_path"] = str(root / "result.json")
        summary["sources_path"] = str(root / "sources.json")
        evidence = root / "incident-evidence.json"
        if evidence.is_file():
            summary["incident_evidence_path"] = str(evidence)
    print(json.dumps(summary, ensure_ascii=False), flush=True)
    print(report.get("body", ""), flush=True)
    elapsed = time.monotonic()-received
    try:
        if not output.exists():
            output.mkdir(parents=True, exist_ok=False)
            save_json(output / "return-receipt.json", {**summary, "body": report.get("body", "")})
        save_json(output / "response-completed.json", {"elapsed_seconds": elapsed, "within_300_seconds": elapsed <= 300,
                  "meaning": "CLI input loaded through complete stdout output"})
    except OSError as exc:
        print(json.dumps({"archive_warning": str(exc), "answer_already_printed": True}, ensure_ascii=False), flush=True)
    return report


def save_json(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2), encoding="utf-8")


async def run(output, input_path, *, runtime_factory=None):
    received = time.monotonic()
    try:
        state = json.loads(Path(input_path).read_text(encoding="utf-8-sig"))
        if not isinstance(state, dict):
            raise ValueError("The input JSON must be an object")
        report = await run_turn(output, state, runtime_factory=runtime_factory, received=received)
        return bool(report.get("body") and (report.get("answer_source") in {"model", "program_verified", "program_clarification"}
                                           or report.get("delivery_status") == "duplicate"))
    except (OSError, ValueError) as exc:
        print(json.dumps({"execution_status": "execution_error", "answer_status": "none", "error": str(exc)}, ensure_ascii=False), flush=True)
        return False


async def chat(incident_id=None, root=None):
    root = Path(root or settings.WORKSPACE_ROOT / "chat")
    while True:
        try:
            question = input("你 > ").strip()
        except (EOFError, KeyboardInterrupt):
            return True
        if question in {"/exit", "/quit"}:
            return True
        if not question:
            continue
        state = {"incident_text": question}
        if incident_id:
            state["incident_id"] = incident_id
        report = await run_turn(root / ("turn-" + uuid.uuid4().hex), state)
        incident_id = report.get("incident_id") or incident_id


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path, nargs="?")
    parser.add_argument("input", type=Path, nargs="?", help="JSON: incident_text, target_*, query_window; deadline is optional")
    parser.add_argument("--chat", action="store_true", help="Accept successive questions, /exit quits")
    parser.add_argument("--incident-id", help="Resume an incident in --chat mode")
    args = parser.parse_args()
    if args.chat and args.input is None:
        ok = asyncio.run(chat(args.incident_id, args.output))
    elif not args.chat and args.output and args.input and not args.incident_id:
        ok = asyncio.run(run(args.output, args.input))
    else:
        parser.error("Use OUTPUT INPUT, or --chat [--incident-id ID] [OUTPUT_ROOT]")
    raise SystemExit(0 if ok else 1)
