"""Resolve archived pointers after the local checkout has been renamed."""

from pathlib import Path


_REPO = Path(__file__).resolve().parents[1]
_PREVIOUS_CHECKOUTS = ("RCAgent", "RCAgent-multiturn")


def resolve_archive_path(location):
    """Keep existing pointers and rebase missing ones within the migrated var tree."""
    path = Path(location)
    try:
        return path.resolve(strict=True)
    except FileNotFoundError:
        for name in _PREVIOUS_CHECKOUTS:
            previous = _REPO.parent / name / "var"
            if path.is_relative_to(previous):
                current = (_REPO / "var" / path.relative_to(previous)).resolve(strict=True)
                if not current.is_relative_to(_REPO / "var"):
                    raise ValueError("Archived path is outside the migrated var directory")
                return current
        raise
