"""Load the batch inputs, check prepared files, and resolve the approved endpoints."""

import asyncio
import hashlib
import ipaddress
import json
import os
import shutil
import socket
import subprocess
import sys
from datetime import datetime, timedelta, timezone
from importlib.metadata import version
from pathlib import Path
from urllib.parse import urlsplit

from dotenv import dotenv_values


HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
BEIJING = timezone(timedelta(hours=8))
RUNTIME_DIRS = {
    "agents", "config", "context", "domains", "models", "platforms", "prompts",
    "skills", "tools", "utils", "workflow", "workspace",
}
RUNTIME_FILES = {
    "graph.py", "langgraph.json", "pyproject.toml", "README.md", "NOTICE.md",
    "local_testing/__init__.py", "local_testing/run_investigation.py",
}
PRIVATE_NETWORKS = tuple(map(ipaddress.ip_network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7")))
ALI_TOKEN_PLAN_URL = "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
ALI_TOKEN_PLAN_MODEL = "deepseek-v4.1-flash"
ALI_TOKEN_PLAN_CONFIG_TAG = "1017"


def stamp():
    return datetime.now(BEIJING).isoformat()


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8-sig"))


def save_json(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def fingerprint(files):
    identity = "".join(f"{path}\0{digest}\n" for path, digest in sorted(files.items()))
    return hashlib.sha256(identity.encode()).hexdigest()


def verify_hashes(root, files):
    for name, expected in files.items():
        if sha(root / name) != expected:
            raise ValueError(f"已备产物指纹不匹配 {name}")


def git(*args):
    return subprocess.check_output(["git", "-C", str(REPO), *args], timeout=15).decode("utf-8")


def freeze_candidate(root):
    tracked = git("ls-files", "--cached", "--others", "--exclude-standard", "-z").split("\0")
    names = {name for name in tracked if name in RUNTIME_FILES or name.split("/")[0] in RUNTIME_DIRS}
    root.mkdir()
    files = {}
    for name in sorted(names):
        target = root / name
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(REPO / name, target)
        files[name] = sha(target)
    return {"git_head": git("rev-parse", "HEAD").strip(), "sha256": fingerprint(files), "files": files}


def prepare(root, manifest):
    if sys.version_info[:2] != (3, 13):
        raise RuntimeError("需要 Python 3.13")
    prepared = REPO / manifest["prepared"]
    assets = prepared / "http"
    products = {"prd46": prepared / "prd46", "prd50": root / "prd50-code"}
    baseline = read_json(prepared / "prd46-manifest.json")
    verify_hashes(products["prd46"], baseline["files"])
    if fingerprint(baseline["files"]) != baseline["sha256"]:
        raise ValueError("PRD46 基线清单指纹不匹配")
    build = read_json(assets / "manifest.json")
    verify_hashes(assets, build)
    node_version = subprocess.check_output([manifest["node"], "--version"], text=True, timeout=10).strip()
    if not os.access(assets / "gateway-phase5-linux", os.X_OK):
        raise ValueError("已备原生 MCP 二进制缺少执行权限")

    inputs = root / "inputs"
    inputs.mkdir()
    window = None
    input_hashes = {}
    for case, name in manifest["cases"].items():
        target = inputs / f"{case}.json"
        shutil.copyfile(HERE / name, target)
        body = read_json(target)
        times = body["query_window"]
        if (
            set(body) != {"incident_text", "query_window", "review_mode"}
            or not body["incident_text"].strip() or body["review_mode"] != "program"
            or type(times.get("start_time")) is not int or type(times.get("end_time")) is not int
            or times["end_time"] - times["start_time"] < 120
        ):
            raise ValueError(f"{case} 必须使用原题、绝对时间窗和程序复核")
        current = {"start": times["start_time"], "end": times["end_time"]}
        if window and current != window:
            raise ValueError("两个题目的绝对时间窗不一致")
        window = current
        input_hashes[case] = sha(target)

    candidate = freeze_candidate(products["prd50"])
    for name, source in (("prd46", baseline), ("prd50", candidate)):
        save_json(root / f"{name}-manifest.json", source)
    versions = {name: version(name) for name in (
        "httpx", "mcp", "langgraph", "langchain-openai", "python-dotenv", "jsonschema",
    )}
    return products, assets, window, {
        "python": sys.version.split()[0], "python_path": sys.executable, "node": node_version,
        "packages": versions, "sources": {
            name: {"path": str(products[name]), "git_head": source["git_head"], "sha256": source["sha256"]}
            for name, source in (("prd46", baseline), ("prd50", candidate))
        },
        "mcp_build_sha256": build, "input_sha256": input_hashes, "window": window,
    }


def private_address(address):
    ip = ipaddress.ip_address(address)
    if isinstance(ip, ipaddress.IPv6Address) and ip.ipv4_mapped:
        ip = ip.ipv4_mapped
    return ip.is_loopback or any(ip in network for network in PRIVATE_NETWORKS)


async def verify_endpoint(url):
    route = urlsplit(url)
    if (
        route.scheme not in {"http", "https"} or not route.hostname
        or route.username or route.password or route.query or route.fragment
    ):
        raise ValueError("内网联调端点必须是无凭据和查询参数的 HTTP(S) URL")
    loop = asyncio.get_running_loop()
    addresses = await asyncio.wait_for(loop.getaddrinfo(
        route.hostname, route.port or (443 if route.scheme == "https" else 80),
        type=socket.SOCK_STREAM,
    ), 4)
    if not addresses or not all(private_address(entry[4][0]) for entry in addresses):
        raise ValueError("内网联调端点必须解析到本机回环或内网私有地址")
    return route


async def verify_model_endpoint(url, *, ali_token_plan=False):
    if not ali_token_plan:
        return await verify_endpoint(url)
    if url.rstrip("/") != ALI_TOKEN_PLAN_URL:
        raise ValueError("阿里 Token Plan 实验需要已配置的阿里云北京兼容端点")
    return urlsplit(ALI_TOKEN_PLAN_URL)


def credentials(prepared):
    file = prepared / "model.env"
    values = dotenv_values(REPO / ".env", interpolate=False)
    override = dotenv_values(file, interpolate=False) if file.is_file() else {}
    keys = ("RCAGENT_LLM_BASE_URL", "RCAGENT_LLM_MODEL", "RCAGENT_LLM_API_KEY")
    explicit_model = any(key in override for key in keys)
    if explicit_model:
        selected = {key: override.get(key) or "" for key in keys}
        if not selected[keys[0]] or not selected[keys[1]]:
            raise ValueError("model.env 缺少模型地址或模型名")
    else:
        selected = {key: os.environ.get(key) or values.get(key) or "" for key in keys}
    return selected, override, explicit_model


def process_env():
    stripped = ("RCAGENT_", "OPENAI_", "LANGCHAIN_", "LANGSMITH_", "OTEL_")
    env = {
        key: value for key, value in os.environ.items()
        if not key.startswith(stripped) and not key.lower().endswith("_proxy") and key != "PYTHONPATH"
    }
    return {**env, "PYTHONDONTWRITEBYTECODE": "1", "PYTHONUNBUFFERED": "1", "PYTHONUTF8": "1",
            "TZ": "Asia/Shanghai", "NO_PROXY": "*"}
