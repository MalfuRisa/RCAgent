"""Project guidance, kept separate from evidence and read coverage."""

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1] / "skills"
NAMES = (
    "kylin-insights-observability",
    "planning-investigation",
    "submitting-observations",
    "continuing-investigation",
    "finalizing-investigation",
)


def _resources(name):
    """Only the entry and its direct Markdown links are readable."""
    if name not in NAMES:
        raise ValueError("unknown skill")
    base = (ROOT / name).resolve()
    if not base.is_relative_to(ROOT.resolve()):
        raise ValueError("skill path outside registry")
    entry = base / "SKILL.md"
    if not entry.resolve().is_relative_to(base):
        raise ValueError("entry outside skill directory")
    text = entry.read_text(encoding="utf-8")
    header = re.match(r"\A---\n(.*?)\n---(?:\n|$)", text, re.S)
    if (
        not header
        or not re.search(rf"^name: {re.escape(name)}$", header[1], re.M)
        or not re.search(r"^description: .+$", header[1], re.M)
    ):
        raise ValueError("invalid skill metadata")
    allowed = {"SKILL.md"}
    allowed.update(re.findall(r"\]\((references/[a-z0-9-]+\.md)\)", text))
    return base, text, allowed


def load(name, resource):
    base, entry, allowed = _resources(name)
    if resource not in allowed or "\\" in resource or Path(resource).is_absolute():
        raise ValueError("resource not in direct skill allowlist")
    target = (base / resource).resolve()
    if not target.is_relative_to(base) or not target.is_relative_to(ROOT.resolve()):
        raise ValueError("resource outside skill directory")
    content = entry if resource == "SKILL.md" else target.read_text(encoding="utf-8")
    return content, sorted(allowed)


def directory():
    result = []
    for name in NAMES:
        try:
            _, text, _ = _resources(name)
            description = re.search(r"^description: (.+)$", text, re.M)
            if not description:
                raise ValueError("missing skill description")
            result.append(
                {"name": name, "description": description[1], "read": "read_skill"}
            )
        except (OSError, ValueError):
            result.append(
                {
                    "name": name,
                    "status": "unavailable",
                    "reason": "skill metadata unavailable",
                }
            )
    return result
