"""Prepare, preflight, and execute the PRD50 intranet comparison."""

import argparse
import asyncio
import os
import signal
import time
from contextlib import AsyncExitStack, contextmanager
from pathlib import Path

import httpx

from .preflight import check_http, probe_controller, probe_model, querier_reference, scorecard
from .processes import enter_controller_forward, enter_local_http, enter_local_model, redacted
from .runs import optional_json, run_case
from .settings import (
    ALI_TOKEN_PLAN_CONFIG_TAG, ALI_TOKEN_PLAN_MODEL, HERE, REPO, credentials, prepare,
    process_env, read_json, save_json, stamp, verify_model_endpoint,
)


def describe_failure(error, values):
    if isinstance(error, BaseExceptionGroup):
        return " / ".join(describe_failure(item, values) for item in error.exceptions)
    return redacted(f"{type(error).__name__}: {error}".strip(), values)


class Batch:
    def __init__(self, root, manifest, mode, *, ali_token_plan=False):
        self.root, self.mode = root, mode
        self.ali_token_plan = ali_token_plan
        self.started = stamp()
        self.preflight = root / "preflight"
        self.preflight.mkdir()
        self.stages, self.secrets, self.runs = [], [], {}
        self.stage_name = None
        self.manifest = manifest

    @contextmanager
    def stage(self, name):
        self.stage_name = name
        began = time.monotonic()
        record = {"stage": name, "started_at": stamp()}
        print(f"预检 {name}", flush=True)
        try:
            yield
        except BaseException as exc:
            record.update(status="cancelled" if isinstance(exc, asyncio.CancelledError) else "blocked",
                          reason=describe_failure(exc, self.secrets))
            raise
        else:
            record["status"] = "passed"
        finally:
            record.update(finished_at=stamp(), seconds=time.monotonic() - began)
            self.stages.append(record)
            save_json(self.preflight / "stages.json", self.stages)

    def summary(self, status, reason=None):
        if self.mode == "live":
            for case, version in self.manifest["runs"]:
                name = f"{case}-{version}"
                if name not in self.runs:
                    run = optional_json(self.root / name / "run.json")
                    self.runs[name] = run or {
                        "case": case, "version": version, "status": "blocked",
                        "stage": self.stage_name, "reason": reason or "未开始",
                    }
        summary = {
            "status": status, "mode": self.mode, "reason": reason, "started_at": self.started,
            "finished_at": stamp(), "runs": self.runs, "archive": str(self.root),
            "model_profile": "ali_token_plan" if self.ali_token_plan else "private_or_local",
            "timing": {"cli": "从 CLI 接收输入至完整输出", "process": "含 Python 进程启动和结束",
                       "last_required_evidence": "本轮收到两条与独立参照匹配的分钟曲线的最早时间",
                       "model_round_sent": "按模型槽放行的实发轮次 ID 去重，传输尝试与有用量响应另计"},
        }
        save_json(self.root / "summary.json", summary)
        for name, run in self.runs.items():
            print(f"{name} {run['status']} {run.get('reason') or ''}", flush=True)
        if reason:
            print(f"{self.stage_name} {status} {reason}", flush=True)
        print(f"归档 {self.root}", flush=True)
        return 0 if status == "completed" else 130 if status == "cancelled" else 1


async def select_model(stack, batch, selected, explicit):
    url, name, key = (
        selected[var].strip() for var in ("RCAGENT_LLM_BASE_URL", "RCAGENT_LLM_MODEL", "RCAGENT_LLM_API_KEY")
    )
    if batch.ali_token_plan:
        await verify_model_endpoint(url, ali_token_plan=True)
        if name != ALI_TOKEN_PLAN_MODEL or not key:
            raise ValueError(f"阿里 Token Plan 实验需要 {ALI_TOKEN_PLAN_MODEL} 和现有本地凭据")
        return url, name, key, {"provision": "ali_token_plan", "configuration_tag": ALI_TOKEN_PLAN_CONFIG_TAG}
    # The prior public run's endpoint is a historical record, never a runtime default.
    if url and name and (explicit or "maas.aliyuncs.com" not in url):
        try:
            await verify_model_endpoint(url)
        except (OSError, ValueError, TimeoutError):
            if explicit:
                raise
        else:
            return url, name, key or "local-no-auth", {"provision": "configured"}
    prepared = REPO / batch.manifest["prepared"]
    return await enter_local_model(stack, batch.preflight, prepared, batch.manifest["local_model"])


async def model_route(url, *, ali_token_plan=False):
    target = await verify_model_endpoint(url, ali_token_plan=ali_token_plan)
    _, writer = await asyncio.wait_for(
        asyncio.open_connection(target.hostname, target.port or (443 if target.scheme == "https" else 80)),
        30 if ali_token_plan else 5,
    )
    writer.close()
    await writer.wait_closed()


async def check_model_service(batch, url, model, key):
    with batch.stage("model_connectivity"):
        await model_route(url, ali_token_plan=batch.ali_token_plan)
    with batch.stage("model_streaming_tools"):
        if not batch.ali_token_plan:
            proof = await probe_model(url, model, key)
        else:
            attempts = []
            try:
                async with asyncio.timeout(75):
                    for index in range(1, 3):
                        began = time.monotonic()
                        try:
                            proof = await probe_model(url, model, key, ali_token_plan=True)
                        except httpx.TransportError as error:
                            attempts.append({"attempt": index, "status": "transport_failed",
                                             "error_type": type(error).__name__, "seconds": time.monotonic() - began})
                            if index == 2:
                                raise
                            await asyncio.sleep(1)
                        else:
                            attempts.append({"attempt": index, "status": "passed", "seconds": time.monotonic() - began})
                            break
            finally:
                save_json(batch.preflight / "model-probe-attempts.json", attempts)
        save_json(batch.preflight / "model.json", proof)
    return proof


async def controller_route(stack, root, manifest):
    direct = manifest["controller"]
    try:
        await probe_controller(direct, root)
    except OSError as exc:
        target = manifest.get("controller_port_forward")
        if not target:
            raise
        reason = describe_failure(exc, ())
        attempted = {"direct_url": direct, "direct_error": reason, "port_forward_target": target}
        save_json(root / "controller-route.json", attempted)
        print(f"Controller {direct} 直连失败，从同一服务启用本机回环转发", flush=True)
        url = await enter_controller_forward(stack, root, target)
        route = {**attempted, "url": url, "access": "kubernetes_port_forward", "http_health": "passed"}
    else:
        route = {"url": direct, "access": "node_port", "tcp": "passed"}
    save_json(root / "controller-route.json", route)
    return route


def app_env(url, model, key, services, manifest):
    return {
        **process_env(), "RCAGENT_LLM_BASE_URL": url, "RCAGENT_LLM_MODEL": model, "RCAGENT_LLM_API_KEY": key,
        "RCAGENT_MCP_PROFILE": "integrated", "RCAGENT_BUSINESS_MCP_URL": services["business"][0],
        "RCAGENT_NATIVE_MCP_URL": services["native"][0], "RCAGENT_NATIVE_MCP_TOKEN": services["native"][1],
        "RCAGENT_BUSINESS_MCP_TOKEN": services["business"][1], "RCAGENT_BUSINESS_BACKEND_URL": manifest["querier"],
        "RCAGENT_NATIVE_TRACE_REQUESTS": "true", "RCAGENT_NATIVE_WORKER_CONCURRENCY": "5",
        "RCAGENT_NATIVE_MODEL_CONCURRENCY": "1", "RCAGENT_NATIVE_CONCURRENCY": "8",
        "RCAGENT_CONCEPT_NODE": manifest["node"],
    }


async def acceptance(batch):
    manifest = batch.manifest
    root, preflight = batch.root, batch.preflight
    with batch.stage("prepared_files"):
        products, assets, window, environment = prepare(root, manifest)
        environment.update(
            querier=manifest["querier"], controller=manifest["controller"], client_version=manifest["client_version"],
            budgets=manifest["budgets"], review_mode="program",
            concurrency={"models": 1, "workers": 5, "tools": 8},
        )
        save_json(root / "environment.json", environment)
    with batch.stage("private_configuration"):
        selected, override, explicit = credentials(REPO / manifest["prepared"])
        batch.secrets.extend([selected["RCAGENT_LLM_API_KEY"], *(
            value for name, value in override.items() if name.endswith("_TOKEN")
        )])
    async with AsyncExitStack() as stack:
        if batch.mode == "check_local":
            with batch.stage("local_http_discovery"):
                services = await enter_local_http(stack, preflight, assets, manifest, {})
                await check_http(preflight, manifest, window, services)
            return "completed"
        with batch.stage("model_configuration"):
            url, model, key, provision = await select_model(stack, batch, selected, explicit)
            batch.secrets.append(key)
            environment["model"] = {"endpoint": url, "name": model, **provision}
            save_json(root / "environment.json", environment)
        if batch.mode == "check_model":
            await check_model_service(batch, url, model, key)
            return "completed"
        with batch.stage("independent_querier"):
            points = await querier_reference(preflight, manifest, window)
        with batch.stage("reference_scorecard"):
            open_shapes = scorecard(preflight, window, manifest["reference"], points)
        with batch.stage("controller_tcp"):
            route = await controller_route(stack, preflight, manifest)
            manifest = {**manifest, "controller": route["url"]}
            environment.update(controller=route["url"], controller_route=route)
            save_json(root / "environment.json", environment)
        with batch.stage("http_mcp_and_business_values"):
            services = await enter_local_http(stack, preflight, assets, manifest, override)
            batch.secrets.extend(service[1] for service in services.values())
            environment["mcp"] = {kind: {"url": endpoint, "provision": source}
                                  for kind, (endpoint, _, source) in services.items()}
            save_json(root / "environment.json", environment)
            open_discovery = await check_http(preflight, manifest, window, services, points)
            save_json(preflight / "case-readiness.json", {
                "path": "passed", "open": "passed" if open_shapes and open_discovery else "blocked",
                "open_independent_shapes": open_shapes, "open_discovery_contains_both_targets": open_discovery,
            })
        proof = await check_model_service(batch, url, model, key)
        environment["model"]["reported_model"] = proof["reported_model"]
        save_json(root / "environment.json", environment)
        env = app_env(url, model, key, services, manifest)
        for case, version in manifest["runs"]:
            name = f"{case}-{version}"
            if case == "open" and not (open_shapes and open_discovery):
                batch.runs[name] = {"case": case, "version": version, "status": "blocked",
                                    "reason": "开放题的关键现象或发现入口缺少参照，保留双路径对照"}
                continue
            batch.stage_name = name
            batch.runs[name] = await run_case(root, case, version, products[version], manifest, env, window, points)
    return "completed" if all(run["status"] == "completed" for run in batch.runs.values()) else "finished_with_issues"


async def main(root, mode, *, ali_token_plan=False, only_run=None):
    # The runner and both subprocess versions use the same no-proxy route.
    for name in tuple(os.environ):
        if name.lower().endswith("_proxy"):
            os.environ.pop(name)
    manifest = read_json(HERE / "manifest.json")
    if only_run:
        matching = [entry for entry in manifest["runs"] if "-".join(entry) == only_run]
        if not matching:
            raise ValueError(f"联调清单没有个案 {only_run}")
        manifest["runs"] = matching
    batch = Batch(root, manifest, mode, ali_token_plan=ali_token_plan)
    task = asyncio.current_task()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(sig, task.cancel)
    try:
        status = await acceptance(batch)
    except asyncio.CancelledError:
        return batch.summary("cancelled", "用户取消，已退出本批拥有的进程")
    except Exception as exc:
        return batch.summary("blocked", describe_failure(exc, batch.secrets))
    return batch.summary(status)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("archive", type=Path)
    parser.add_argument("--ali-token-plan", action="store_true")
    flags = parser.add_mutually_exclusive_group()
    flags.add_argument("--check-local", action="store_true")
    flags.add_argument("--check-model", action="store_true")
    flags.add_argument("--run", help="Run one case from the manifest, for example path-prd50")
    parsed = parser.parse_args()
    mode = "check_local" if parsed.check_local else "check_model" if parsed.check_model else "live"
    raise SystemExit(asyncio.run(main(parsed.archive.resolve(), mode, ali_token_plan=parsed.ali_token_plan, only_run=parsed.run)))
