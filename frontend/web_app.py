"""Start the local RCAgent page with the configured intranet MCP route."""

import argparse
import asyncio
import json
import os
import secrets
import signal
import sys
from contextlib import AsyncExitStack
from pathlib import Path

from dotenv import dotenv_values, load_dotenv

ROOT = Path(__file__).resolve().parents[1]
if not __package__:
    sys.path.insert(0, str(ROOT))

from frontend.web_runtime import History, Investigations, WebServer  # noqa: E402

PAGE = ROOT / "frontend/build/RCAgent.html"
DATA = ROOT / "var/web"
MANIFEST = ROOT / "local_testing/intranet_acceptance/manifest.json"


def backend_path():
    return ROOT


def local_identity(allocate):
    path = DATA / "local-http.json"
    if not path.is_file():
        identity = {"ports": allocate(3), "token": secrets.token_urlsafe(32)}
        with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w", encoding="utf-8") as stream:
            json.dump(identity, stream)
    return json.loads(path.read_text(encoding="utf-8"))


def configure_environment():
    for name in list(os.environ):
        if name.lower().endswith("_proxy"):
            os.environ.pop(name)
    os.environ["NO_PROXY"] = "*"
    load_dotenv(ROOT / ".env", override=False)
    if not all(os.getenv(key) for key in ("RCAGENT_LLM_API_KEY", "RCAGENT_LLM_BASE_URL", "RCAGENT_LLM_MODEL")):
        raise RuntimeError("请在 RCAgent 的 .env 中配置模型地址、名称和凭据。")
    os.environ["RCAGENT_WORKSPACE_ROOT"] = str(DATA / "workspace")


async def check_querier(url, verify):
    endpoint = await verify(url)
    try:
        _, writer = await asyncio.wait_for(
            asyncio.open_connection(endpoint.hostname, endpoint.port or (443 if endpoint.scheme == "https" else 80)), 5,
        )
    except (OSError, TimeoutError):
        raise RuntimeError("无法访问内网 Querier。请检查本机内网连接。") from None
    writer.close()
    await writer.wait_closed()


async def connect_mcp(stack, manifest, log):
    from local_testing.intranet_acceptance import preflight, processes, settings
    from local_testing.intranet_acceptance.__main__ import controller_route

    prepared = ROOT / manifest["prepared"]
    override = dotenv_values(prepared / "model.env", interpolate=False)
    for kind in ("BUSINESS", "NATIVE"):
        name = "RCAGENT_" + kind + "_MCP_"
        if os.getenv(name + "URL"):
            override["RCAGENT_PRD50_" + kind + "_MCP_URL"] = os.environ[name + "URL"]
            override["RCAGENT_PRD50_" + kind + "_MCP_TOKEN"] = os.getenv(name + "TOKEN", "")

    owned = [kind for kind in ("BUSINESS", "NATIVE") if not override.get("RCAGENT_PRD50_" + kind + "_MCP_URL")]
    assets = prepared / "http"
    identity = {}
    if owned:
        settings.verify_hashes(assets, settings.read_json(assets / "manifest.json"))
        await check_querier(manifest["querier"], settings.verify_endpoint)
        if "NATIVE" in owned:
            route = await controller_route(stack, log, manifest)
            manifest = {**manifest, "controller": route["url"]}
        identity = local_identity(processes.loopback_ports)

    services = await processes.enter_local_http(
        stack, log, assets, manifest, override,
        ports=identity.get("ports"), native_token=identity.get("token"),
    )
    os.environ["RCAGENT_MCP_PROFILE"] = "integrated"
    for kind, (url, token, _) in services.items():
        prefix = "RCAGENT_" + kind.upper() + "_MCP_"
        os.environ[prefix + "URL"] = url
        os.environ[prefix + "TOKEN"] = token
        async with asyncio.timeout(12), preflight.mcp_session(url, token) as (session, info):
            tools = (await session.list_tools()).tools
            if not tools:
                raise RuntimeError(f"{kind} HTTP MCP 未返回可用工具。")
            settings.save_json(log / (kind + "-discovery.json"), {
                "identity": info, "tools": [tool.name for tool in tools],
            })
            print(f"HTTP MCP {kind}: {len(tools)} 个工具", flush=True)

    for key in ("RCAGENT_BUSINESS_BACKEND_URL", "RCAGENT_V5_QUERIES_HTTP_URL"):
        os.environ.setdefault(key, manifest["querier"])
    os.environ.setdefault("RCAGENT_CONCEPT_NODE", manifest["node"])


async def serve(port, check_only):
    if not PAGE.is_file():
        raise RuntimeError("请先用启动脚本生成前端页面。")
    configure_environment()

    from local_testing.intranet_acceptance.settings import stamp

    manifest = json.loads(MANIFEST.read_text(encoding="utf-8-sig"))
    log = DATA / "startup" / (stamp().replace(":", "-") + "_" + secrets.token_hex(4))
    log.mkdir(parents=True)
    print(f"RCAgent backend: {backend_path().name}", flush=True)
    print("正在连接内网 HTTP MCP", flush=True)
    async with AsyncExitStack() as stack:
        await connect_mcp(stack, manifest, log)
        if check_only:
            print("RCAGENT_WEB_CHECK_OK", flush=True)
            return

        from config import settings
        from graph import build_parent_graph
        from workflow.investigation import cancel
        from workspace.incident_turns import access_scope

        runs = DATA / "runs"
        runs.mkdir(exist_ok=True)
        history = History(settings.WORKSPACE_ROOT / "workspace.sqlite3", runs, access_scope())
        app = Investigations(build_parent_graph(), cancel, history, settings.LLM_MODEL)
        server = WebServer(port, PAGE, app)
        thread = asyncio.create_task(asyncio.to_thread(server.serve_forever))
        print(f"RCAGENT_WEB_READY {server.origin}", flush=True)
        try:
            await asyncio.Future()
        finally:
            await app.close()
            await asyncio.to_thread(server.shutdown)
            await thread
            server.server_close()


async def run(port, check_only):
    import fcntl

    loop = asyncio.get_running_loop()
    main = asyncio.current_task()
    for signum in (signal.SIGINT, signal.SIGTERM):
        loop.add_signal_handler(signum, main.cancel)
    print(f"RCAGENT_WEB_PID {os.getpid()}", flush=True)
    DATA.mkdir(parents=True, exist_ok=True)
    with (DATA / "startup.lock").open("a", encoding="utf-8") as lock:
        try:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError("RCAgent Web 正在启动或运行，请在已有窗口查看。") from None
        try:
            await serve(port, check_only)
        except asyncio.CancelledError:
            pass


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, default=8765)
    parser.add_argument("--check-only", action="store_true")
    args = parser.parse_args()
    try:
        asyncio.run(run(args.port, args.check_only))
    except Exception as exc:
        from traceback import format_exc
        message = str(exc) if isinstance(exc, RuntimeError) else type(exc).__name__
        details = format_exc()
        for key, value in os.environ.items():
            if value and (key.endswith("_TOKEN") or key.endswith("_API_KEY")):
                message = message.replace(value, "[REDACTED]")
                details = details.replace(value, "[REDACTED]")
        if DATA.is_dir():
            (DATA / "web-startup-error.log").write_text(details, encoding="utf-8")
        print("RCAgent Web 启动失败。 " + message, file=sys.stderr, flush=True)
        raise SystemExit(1) from None
