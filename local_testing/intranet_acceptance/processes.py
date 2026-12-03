"""Bound the lifetime of local processes owned by one acceptance batch."""

import asyncio
import os
import secrets
import signal
import socket
from contextlib import asynccontextmanager

import httpx

from platforms.business_policy import BUSINESS_READS

from .settings import process_env, read_json, sha, verify_endpoint


def redacted(text, values):
    for value in values:
        if value:
            text = text.replace(value, "[REDACTED]")
    return text


def loopback_ports(count):
    sockets = [socket.socket() for _ in range(count)]
    try:
        for sock in sockets:
            sock.bind(("127.0.0.1", 0))
        return [sock.getsockname()[1] for sock in sockets]
    finally:
        for sock in sockets:
            sock.close()


async def stop(process):
    if process.returncode is not None:
        return
    # Every process passed here was started in its own session by this module.
    try:
        os.killpg(process.pid, signal.SIGTERM)
        await asyncio.wait_for(process.wait(), 5)
    except ProcessLookupError:
        await process.wait()
    except TimeoutError:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        await asyncio.wait_for(process.wait(), 5)


async def log_output(process, stream, values, on_line=None):
    async for line in process.stdout:
        text = redacted(line.decode("utf-8", errors="replace"), values)
        stream.write(text)
        stream.flush()
        if on_line is not None:
            on_line(text)


@asynccontextmanager
async def logged_process(argv, log, *, env, values=(), cwd=None, on_line=None):
    with log.open("w", encoding="utf-8") as stream:
        process = await asyncio.create_subprocess_exec(
            *map(str, argv), cwd=cwd, env=env, start_new_session=True,
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT,
            limit=2 * 1024 * 1024,
        )
        drain = asyncio.create_task(log_output(process, stream, values, on_line))
        try:
            yield process
        finally:
            await stop(process)
            await asyncio.wait_for(drain, 5)


async def wait_health(process, url, *, timeout=25, expected=None):
    async with asyncio.timeout(timeout), httpx.AsyncClient(trust_env=False, timeout=2) as client:
        while process.returncode is None:
            try:
                reply = await client.get(url)
                if reply.is_success and (expected is None or expected in reply.text):
                    return
            except httpx.TransportError:
                pass
            await asyncio.sleep(0.25)
    raise RuntimeError(f"本地服务在就绪前退出，详见服务日志（exit {process.returncode}）")


async def enter_controller_forward(stack, root, target):
    port, = loopback_ports(1)
    url = f"http://127.0.0.1:{port}"
    process = await stack.enter_async_context(logged_process(
        [
            "kubectl", "-n", target["namespace"], "port-forward", "--address=127.0.0.1",
            f"service/{target['service']}", f"{port}:{target['port']}", "--pod-running-timeout=15s",
        ],
        root / "controller-port-forward.log", env=process_env(), cwd=root,
    ))
    await wait_health(process, url + target["health_path"])
    return url


async def enter_local_http(stack, root, assets, manifest, override, *, ports=None, native_token=None):
    services = {}
    for kind in ("business", "native"):
        prefix = f"RCAGENT_PRD50_{kind.upper()}_MCP_"
        url = override.get(prefix + "URL") or ""
        if url:
            await verify_endpoint(url)
            services[kind] = (url, override.get(prefix + "TOKEN") or "", "configured")

    ai_port, business_port, native_port = ports or loopback_ports(3)
    if "business" not in services:
        ai, business = f"http://127.0.0.1:{ai_port}", f"http://127.0.0.1:{business_port}"
        env = {
            **process_env(), "HOST": "127.0.0.1", "PORT": str(ai_port), "DB_PATH": ":memory:",
            "AUTH_MODE": "disabled", "INSIGHTS_BASE_URL": manifest["querier"],
            "INSIGHTS_CLIENT_VERSION": manifest["client_version"], "INSPECTION_ENABLED": "false",
            "AGENT_API_ENABLED": "true", "LOG_LEVEL": "warn", "AI_SECRET_KEY": secrets.token_hex(32),
            "KYLIN_INSIGHTS_URL": ai, "KYLIN_INSIGHTS_READONLY": "true", "KYLIN_INSIGHTS_CHART_FILES": "false",
            "MCP_HTTP_HOST": "127.0.0.1", "MCP_HTTP_PORT": str(business_port),
            "MCP_HTTP_ALLOW_ANONYMOUS_LOCAL": "true", "KYLIN_INSIGHTS_TOOLS": ",".join(sorted(BUSINESS_READS)),
        }
        adapter = await stack.enter_async_context(logged_process(
            [manifest["node"], assets / "ai-runtime.mjs"], root / "adapter.log",
            env=env, values=(env["AI_SECRET_KEY"],), cwd=root,
        ))
        await wait_health(adapter, ai + "/ai-api/v1/health")
        server = await stack.enter_async_context(logged_process(
            [manifest["node"], assets / "kylin-insights.mjs", "serve"], root / "business-mcp.log",
            env=env, values=(env["AI_SECRET_KEY"],), cwd=root,
        ))
        await wait_health(server, business + "/healthz")
        services["business"] = (business + "/ai-api/mcp", "", "owned")
    if "native" not in services:
        native = f"http://127.0.0.1:{native_port}"
        token = native_token or secrets.token_urlsafe(32)
        env = {
            **process_env(), "QUERIES_HTTP_BASE_URL": manifest["querier"],
            "SERVER_HTTP_BASE_URL": manifest["controller"], "MCP_GATEWAY_ADDR": f"127.0.0.1:{native_port}",
            "MCP_TOOLSET": "observe", "GATEWAY_AUTH_TOKEN": token,
        }
        server = await stack.enter_async_context(logged_process(
            [assets / "gateway-phase5-linux"], root / "native-mcp.log", env=env, values=(token,), cwd=root,
        ))
        await wait_health(server, native + "/ping", expected="insights-mcp-v5-http")
        async with httpx.AsyncClient(trust_env=False, timeout=5) as client:
            denied = await client.post(native + "/mcp", json={})
            if denied.status_code != 401:
                raise RuntimeError("原生 MCP 的本地鉴权验证失败")
        services["native"] = (native + "/mcp", token, "owned")
    return services


async def enter_local_model(stack, root, prepared, config):
    receipt = read_json(prepared / "model" / "runtime.json")
    server = prepared / "model" / receipt["server"]
    weights_path = prepared / "model" / receipt["weights"]
    if receipt["model"] != config["name"]:
        raise ValueError("已备本机模型与本批清单不一致")
    if sha(server) != receipt["server_sha256"] or sha(weights_path) != receipt["weights_sha256"]:
        raise ValueError("本机模型运行器或权重指纹不匹配")
    port, = loopback_ports(1)
    url = f"http://127.0.0.1:{port}"
    name = receipt["model"]
    command = [
        server, "--model", weights_path, "--alias", name, "--host", "127.0.0.1", "--port", port,
        "--ctx-size", config["context"], "--threads", config["threads"], "--parallel", "1",
        "--jinja", "--no-webui",
    ]
    task = await stack.enter_async_context(logged_process(
        command, root / "local-model.log", env=process_env(), cwd=root,
    ))
    await wait_health(task, url + "/health", timeout=90)
    return url + "/v1", name, "local-no-auth", {
        "provision": "owned_loopback", "model_sha256": receipt["weights_sha256"],
        "runtime": receipt["runtime"], "runtime_sha256": receipt["server_sha256"],
        "context": config["context"], "threads": config["threads"],
    }
