"""Environment settings used by the investigation runtime."""

import os
from pathlib import Path

from dotenv import load_dotenv


ROOT_DIR = Path(__file__).resolve().parents[1]
load_dotenv(ROOT_DIR / ".env", verbose=True)


def _positive_setting(name: str, default: int) -> int:
    value = int(os.environ.get("RCAGENT_" + name, default))
    if value <= 0:
        raise ValueError("RCAGENT_" + name + " must be positive")
    return value


def _nonnegative_float(name: str, default: float) -> float:
    value = float(os.environ.get("RCAGENT_" + name, default))
    if value < 0 or value != value or value == float("inf"):
        raise ValueError("RCAGENT_" + name + " must be finite and nonnegative")
    return value


LLM_BASE_URL = os.environ.get("RCAGENT_LLM_BASE_URL", "").strip()
LLM_API_KEY = (
    os.environ.get("RCAGENT_LLM_API_KEY", "").strip()
    or os.environ.get("OPENAI_API_KEY", "").strip()
)
LLM_MODEL = os.environ.get("RCAGENT_LLM_MODEL", "gpt-5-mini").strip()

WORKSPACE_ROOT = Path(
    os.environ.get("RCAGENT_WORKSPACE_ROOT", ROOT_DIR / "var/incident-workspaces")
)
if not WORKSPACE_ROOT.is_absolute():
    raise ValueError("RCAGENT_WORKSPACE_ROOT must be absolute")

ALLOWED_NAMESPACES = [
    value.strip()
    for value in os.environ.get("RCAGENT_ALLOWED_NAMESPACES", "*").split(",")
    if value.strip()
]
if not ALLOWED_NAMESPACES:
    raise ValueError("RCAGENT_ALLOWED_NAMESPACES must not be empty")

INVESTIGATION_IDLE_TIMEOUT = float(os.getenv("RCAGENT_INVESTIGATION_IDLE_TIMEOUT", "300"))
INVESTIGATION_CONNECT_TIMEOUT = _positive_setting("INVESTIGATION_CONNECT_TIMEOUT", 30)
NATIVE_MCP_TIMEOUT = float(os.getenv("RCAGENT_NATIVE_MCP_TIMEOUT", "300"))
NATIVE_CONCURRENCY = int(os.getenv("RCAGENT_NATIVE_CONCURRENCY", "8"))
NATIVE_WORKER_CONCURRENCY = int(os.getenv("RCAGENT_NATIVE_WORKER_CONCURRENCY", "5"))
NATIVE_MODEL_CONCURRENCY = int(os.getenv("RCAGENT_NATIVE_MODEL_CONCURRENCY", "1"))
NATIVE_TRACE_REQUESTS = os.getenv("RCAGENT_NATIVE_TRACE_REQUESTS", "false").lower() == "true"
MODEL_CONTEXT_TOKENS = int(os.getenv("RCAGENT_MODEL_CONTEXT_TOKENS", "0")) or None
MODEL_OUTPUT_RESERVE_TOKENS = int(os.getenv("RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS", "0"))
CLOSEOUT_MIN_INVESTIGATION_MARGIN = _nonnegative_float("CLOSEOUT_MIN_INVESTIGATION_MARGIN", 10)
PLANNER_READ_BUDGET_CHARS = _positive_setting("PLANNER_READ_BUDGET_CHARS", 8000)

# Bounds for selecting older turns during incident compaction.
CONTEXT_MAX_CHARS = _positive_setting("CONTEXT_MAX_CHARS", 96000)
CONTEXT_HARD_MAX_CHARS = _positive_setting("CONTEXT_HARD_MAX_CHARS", 512000)
