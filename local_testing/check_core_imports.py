"""Check that the shipped entry points still reach every core module."""

import argparse
import ast
import json
from importlib.util import resolve_name
from pathlib import Path


CORE = {"agents", "config", "context", "models", "platforms", "workflow", "workspace"}
LOCAL = CORE | {
    "graph", "frontend", "local_testing", "domains", "evaluation",
    "experiments_runner", "prompts", "tools", "utils",
}
ENTRY_POINTS = (
    "graph", "frontend.web_app", "local_testing.run_investigation",
    "local_testing.intranet_acceptance.__main__", "local_testing.multiturn_acceptance",
    "local_testing.prd56_acceptance", "local_testing.replay_prd46",
    "local_testing.replay_prd50", "local_testing.replay_prd56",
    "local_testing.replay_multiturn", "local_testing.replay_multiturn_edges",
)
RETAINED_TESTS = tuple(
    f"local_testing.tests.{name}"
    for name in ("test_core_investigation", "test_incident_turns", "test_prd46_evidence_ready")
)


def module_name(path):
    parts = path.with_suffix("").parts
    return ".".join(parts[:-1] if parts[-1] == "__init__" else parts)


def module_parents(name):
    parts = name.split(".")
    return {".".join(parts[:length]) for length in range(1, len(parts) + 1)}


def imports(path, module, available):
    package = module if path.name == "__init__.py" else module.rpartition(".")[0]
    for node in ast.walk(ast.parse(path.read_bytes(), filename=str(path))):
        if isinstance(node, ast.Import):
            yield from (item.name for item in node.names)
        elif isinstance(node, ast.ImportFrom):
            base = "." * node.level + (node.module or "")
            if node.level:
                base = resolve_name(base, package)
            yield base
            for item in node.names:
                member = f"{base}.{item.name}"
                if member in available:
                    yield member
        elif isinstance(node, ast.Call) and node.args and isinstance(node.args[0], ast.Constant):
            function = node.func
            name = getattr(function, "id", getattr(function, "attr", ""))
            value = node.args[0].value
            if name in {"import_module", "__import__"} and isinstance(value, str):
                yield resolve_name(value, package) if value.startswith(".") else value


def scan(root, *, prune_plan=False):
    paths = [root / "graph.py"]
    for package in sorted(LOCAL - {"graph"}):
        paths.extend((root / package).rglob("*.py"))
    modules = {module_name(path.relative_to(root)): path for path in paths if path.is_file()}
    available = set().union(*(module_parents(name) for name in modules))
    tests = RETAINED_TESTS if prune_plan else tuple(
        name for name in modules if name.startswith("local_testing.tests.test_")
    )
    roots = set(ENTRY_POINTS + tests + ("local_testing.check_core_imports",))
    pending = roots & modules.keys()
    missing = {f"entry point: {name}" for name in roots - modules.keys()}
    reachable = set()
    while pending:
        name = pending.pop()
        if name in reachable:
            continue
        reachable.add(name)
        dependencies = module_parents(name)
        for target in imports(modules[name], name, available):
            if target in available:
                dependencies.update(module_parents(target))
            elif target.partition(".")[0] in LOCAL:
                missing.add(f"{name}: {target}")
        pending.update(dependencies & modules.keys() - reachable)
    core = {name for name in modules if name.partition(".")[0] in CORE}
    dead = modules.keys() - reachable

    def relative(names):
        return sorted(modules[name].relative_to(root).as_posix() for name in names)

    return {
        "entry_points": sorted(roots), "core_module_count": len(core),
        "unreachable_core": relative(dead & core), "unreachable_auxiliary": relative(dead - core),
        "missing_local_imports": sorted(missing), "reachable_core": relative(reachable & core),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prune-plan", action="store_true", help="Use the tests retained by the cleanup")
    parser.add_argument("--json", type=Path, help="Save module paths and missing imports for review")
    args = parser.parse_args()
    result = scan(Path(__file__).resolve().parents[1], prune_plan=args.prune_plan)
    if args.json:
        args.json.write_text(json.dumps(result, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    dead = result["unreachable_core"]
    missing = result["missing_local_imports"]
    print(f"Core modules: {result['core_module_count']}; unreachable: {len(dead)}; missing local imports: {len(missing)}")
    for item in missing:
        print(item)
    if not args.prune_plan:
        for item in dead:
            print(item)
    return not missing and (args.prune_plan or not dead)


if __name__ == "__main__":
    raise SystemExit(0 if main() else 1)
