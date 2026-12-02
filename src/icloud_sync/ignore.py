"""Path ignore and folder inclusion matching for icloud-sync."""

from __future__ import annotations

from collections.abc import Iterable
from fnmatch import fnmatchcase
from pathlib import Path, PurePosixPath


class PathFilter:
    """Filters relative POSIX paths against ignore globs and include_folders."""

    def __init__(
        self,
        ignore_patterns: Iterable[str] = (),
        include_folders: Iterable[str] = (),
    ) -> None:
        self.ignore_patterns: list[str] = [
            p.strip() for p in ignore_patterns if p.strip() and not p.strip().startswith("#")
        ]
        self.include_folders: list[str] = [
            f.strip().strip("/") for f in include_folders if f.strip().strip("/")
        ]

    @classmethod
    def from_local_dir(
        cls,
        local_dir: Path,
        ignore_patterns: Iterable[str] = (),
        include_folders: Iterable[str] = (),
    ) -> PathFilter:
        """Build a PathFilter combining config patterns and optional .icloudignore."""
        patterns = list(ignore_patterns)
        ignore_file = local_dir / ".icloudignore"
        if ignore_file.is_file():
            for line in ignore_file.read_text(encoding="utf-8", errors="ignore").splitlines():
                stripped = line.strip()
                if stripped and not stripped.startswith("#"):
                    patterns.append(stripped)
        return cls(ignore_patterns=patterns, include_folders=include_folders)

    def is_ignored(self, rel_path: str) -> bool:
        """Return True if rel_path (POSIX, no leading slash) should be ignored."""
        norm = rel_path.strip("/")
        if not norm:
            return False

        # Always skip internal temporary download files
        parts = PurePosixPath(norm).parts
        if any(part.startswith(".icloud-sync-tmp-") for part in parts):
            return True

        return any(self._matches(norm, parts, pattern) for pattern in self.ignore_patterns)

    def is_included(self, rel_path: str, *, is_dir: bool = False) -> bool:
        """Return True if rel_path falls inside configured include_folders (or all if empty).

        For directories, ancestor folders of an included folder are also considered
        included so traversal can descend into the target folder.
        """
        if not self.include_folders:
            return True
        norm = rel_path.strip("/")
        if not norm:
            return True
        for folder in self.include_folders:
            if norm == folder or norm.startswith(f"{folder}/"):
                return True
            if is_dir and folder.startswith(f"{norm}/"):
                return True
        return False

    def should_sync(self, rel_path: str, *, is_dir: bool = False) -> bool:
        """Return True if rel_path is included and not ignored."""
        return self.is_included(rel_path, is_dir=is_dir) and not self.is_ignored(rel_path)

    @staticmethod
    def _matches(norm: str, parts: tuple[str, ...], pattern: str) -> bool:
        pat = pattern.strip("/")
        if not pat:
            return False

        # Directory-prefix glob like ".git/**" or "node_modules/**"
        if pat.endswith("/**"):
            prefix = pat[:-3]
            if norm == prefix or norm.startswith(f"{prefix}/"):
                return True
            return bool("/" not in prefix and prefix in parts)

        # Pattern with a path separator matches full relative path
        if "/" in pat:
            return fnmatchcase(norm, pat)

        # Basename pattern matches any path segment (so ".DS_Store" or "*.swp" works anywhere)
        return any(fnmatchcase(part, pat) for part in parts)
