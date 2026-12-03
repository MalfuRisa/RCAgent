"""PRD53 HTTP acceptance using the prepared PRD50 environment."""

import argparse
import asyncio
import os
import subprocess
import sys
from contextlib import AsyncExitStack
from importlib.metadata import version
from pathlib import Path

from dotenv import dotenv_values

from .multiturn_cases import ROOT, WINDOW, execute_turn, expected_answers, input_for, read, save, score_main, stamp


def runtime_fingerprint(infra):
    command = ["git"]
    code = subprocess.check_output([*command, "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
                                   cwd=ROOT, timeout=15).decode("utf-8").split("\0")
    dirs = {"agents", "config", "context", "local_testing", "models", "platforms", "workflow", "workspace", "skills"}
    files = {name: infra.sha(ROOT / name) for name in sorted(set(code))
             if (name == "graph.py" or name.partition("/")[0] in dirs) and (ROOT / name).is_file()}
    return {"checkout": str(ROOT), "head": subprocess.check_output([*command, "rev-parse", "HEAD"], text=True,
                cwd=ROOT, timeout=10).strip(), "sha256": infra.fingerprint(files), "files": files}


def prepare(batch, infra):
    if sys.version_info[:2] != (3, 13):
        raise RuntimeError("HTTP 联调使用已备 Python 3.13")
    assets = ROOT / batch.manifest["prepared"] / "http"
    manifest = read(assets / "manifest.json")
    infra.verify_hashes(assets, manifest)
    if not os.access(assets / "gateway-phase5-linux", os.X_OK):
        raise RuntimeError("已备的 Linux MCP Gateway 缺少执行权限")
    node = subprocess.check_output([batch.manifest["node"], "--version"], text=True, timeout=12).strip()
    import graph
    if Path(graph.__file__).resolve() != ROOT / "graph.py":
        raise RuntimeError("产品图未从本仓库导入")
    fingerprint = runtime_fingerprint(infra)
    save(batch.root / "product-files.json", fingerprint)
    return assets, {
        "python": sys.executable, "python_version": sys.version.split()[0], "node_version": node,
        "product_path": str(ROOT), "product_sha256": fingerprint["sha256"], "window": WINDOW,
        "prepared_http_sha256": manifest, "packages": {name: version(name) for name in
            ("langgraph", "langchain-openai", "mcp", "httpx", "python-dotenv", "jsonschema")},
    }


async def verify_data(preflight, root, manifest, services, independent):
    ref = manifest["reference"]
    async with asyncio.timeout(65):
        async with preflight.mcp_session(*services["native"][:2]) as (session, identity):
            await preflight.discovery(session, identity, root, "native", manifest["mcp_identity"]["native"])
        async with preflight.mcp_session(*services["business"][:2]) as (session, identity):
            await preflight.discovery(session, identity, root, "business", manifest["mcp_identity"]["business"])
            curves = {}
            for label, server in ref["servers"].items():
                args = {"datasetId": "app-path", "metrics": [ref["metric"]], "client": ref["client"],
                        "server": server, "time": WINDOW, "chartFormat": "text"}
                reply = await session.call_tool("insights_metric_history", args)
                raw = reply.structuredContent or {}
                save(root / f"mcp-path-{label}.json", {"arguments": args, "isError": reply.isError, "result": raw})
                points = preflight.mcp_series(raw.get("data") or {}, WINDOW, ref, server)
                if reply.isError or not preflight.matching(points, independent[label]):
                    raise ValueError(f"{label} 曲线与独立 Querier 不一致，见原始预检回执")
                curves[label] = points
    expected = expected_answers(curves["frontend"], curves["operator"])
    save(root / "prd53-truth.json", {"direct_querier": independent, "http_mcp": curves,
                                     "display_answers": expected, "sample_counts": {k: len(v) for k, v in curves.items()}})
    return expected


async def run_main(root, check_local, scenario=None):
    root.mkdir(parents=True, exist_ok=True)
    mode = "prepare_only" if check_local else "live_aliyun_1017_and_http_mcp"
    summary = {"archive": str(root), "mode": mode, "started_at": stamp(), "runs": []}
    stage = "runtime_imports"
    secrets = []
    try:
        from .intranet_acceptance import __main__ as harness, preflight, processes, settings as infra
        manifest = read(ROOT / "local_testing/intranet_acceptance/manifest.json")
        batch = harness.Batch(root, manifest, mode, ali_token_plan=True)
        secrets = batch.secrets
        with batch.stage("prepared_python_node_and_http_assets"):
            assets, environment = prepare(batch, infra)
            save(root / "environment.json", environment)
        if check_local:
            summary["status"] = "prepared"
            return 0
        with batch.stage("private_configuration"):
            source = dotenv_values(ROOT / ".env", interpolate=False)
            names = ("RCAGENT_LLM_BASE_URL", "RCAGENT_LLM_MODEL", "RCAGENT_LLM_API_KEY")
            selected = {name: os.environ.get(name) or source.get(name) or "" for name in names}
            override_file = ROOT / manifest["prepared"] / "model.env"
            override = dotenv_values(override_file, interpolate=False) if override_file.is_file() else {}
            secrets.extend([selected[names[-1]], *(value for name, value in override.items() if name.endswith("_TOKEN"))])
        async with AsyncExitStack() as stack:
            with batch.stage("ali_token_plan_configuration"):
                url, model, key, identity = await harness.select_model(stack, batch, selected, False)
                environment["model"] = {"endpoint": url, "name": model, **identity}
                save(root / "environment.json", environment)
            if scenario is None:
                with batch.stage("independent_querier"):
                    independent = await preflight.querier_reference(batch.preflight, manifest, WINDOW)
            with batch.stage("controller_route"):
                route = await harness.controller_route(stack, batch.preflight, manifest)
                configured = {**manifest, "controller": route["url"]}
            with batch.stage("http_discovery_and_two_reference_curves"):
                services = await processes.enter_local_http(stack, batch.preflight, assets, configured, override)
                secrets.extend(token for _, token, _ in services.values())
                environment["controller_route"] = route
                environment["mcp"] = {family: {"url": endpoint, "provision": provision}
                                      for family, (endpoint, _, provision) in services.items()}
                environment["querier"] = configured["querier"]
                save(root / "environment.json", environment)
                if scenario is None:
                    expected = await verify_data(preflight, batch.preflight, manifest, services, independent)
            if scenario:
                await scenario.preflight(batch, preflight, services)
            proof = await harness.check_model_service(batch, url, model, key)
            environment["model"]["reported_model"] = proof["reported_model"]
            save(root / "environment.json", environment)
            env = harness.app_env(url, model, key, services, configured)
            env["RCAGENT_WORKSPACE_ROOT"] = str(root / "workspace")
            env["RCAGENT_V5_QUERIES_HTTP_URL"] = configured["querier"]
            if scenario:
                return await scenario.execute(batch, env, summary)
            incident_id = None
            for index in range(4):
                batch.stage_name = f"formal_turn_{index + 1}"
                print(f"正式第 {index + 1} 轮开始", flush=True)
                run = await execute_turn(root / f"turn-{index + 1}", input_for(index, incident_id), env,
                                         timeout=manifest["budgets"]["cli_process_timeout"])
                summary["runs"].append(run)
                incident_id = run["identity"]["incident_id"]
                print(f"正式第 {index + 1} 轮 {run['answer_status']}，CLI {run['cli_seconds']} 秒，业务取数 {run['formal_business_calls']} 次", flush=True)
                print(run["body"] or "", flush=True)
                if not incident_id:
                    break
            summary["scores"] = score_main(summary["runs"], expected)
            passed = len(summary["scores"]) == 4 and all(item["passed"] for item in summary["scores"])
            summary["status"] = "passed" if passed else "finished_with_issues"
            summary["manual_input_delay_seconds"] = 0
            return 0 if passed else 1
    except BaseException as exc:
        cancelled = isinstance(exc, (KeyboardInterrupt, asyncio.CancelledError))
        summary.update(status="cancelled" if cancelled else "blocked",
                       stage=batch.stage_name if "batch" in locals() else stage)
        reason = harness.describe_failure(exc, secrets) if "harness" in locals() else str(exc)
        summary["reason"] = reason
        print(f"联调{summary['status']} {reason}", flush=True)
        return 130 if cancelled else 1
    finally:
        if not check_local and scenario is None:
            summary["unstarted_turns"] = list(range(len(summary["runs"]) + 1, 5))
        summary["finished_at"] = stamp()
        save(root / "summary.json", summary)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("--check-local", action="store_true")
    parser.add_argument("--suite", choices=("prd56",))
    args = parser.parse_args()
    scenario = None
    if args.suite == "prd56":
        from .prd56_acceptance import PRD56
        scenario = PRD56()
    raise SystemExit(asyncio.run(run_main(args.archive.resolve(), args.check_local, scenario)))
