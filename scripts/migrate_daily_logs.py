#!/usr/bin/env python3
"""Move flat captures into daily directories. Stop the proxy before running.

Metadata and bodies are not rewritten. Existing daily directories are not scanned.
All inputs and destinations are validated before any files are moved.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
from datetime import datetime
from pathlib import Path
from typing import Any

LOG_NAME = re.compile(
    r"^(?P<stamp>\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}\.\d{3})_"
    r"(?P<id>.+)_(?P<kind>request\.bin|response\.bin|"
    r"request_metadata\.json|response_metadata\.json|metadata\.jsonl)$"
)


def timestamp(value: Any) -> datetime | None:
    if value in (None, "", "0001-01-01T00:00:00Z"):
        return None
    if not isinstance(value, str):
        raise ValueError("timestamp must be a string")
    # Keep the encoded timezone/date, rather than converting to local time or UTC.
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def records(path: Path):
    with path.open(encoding="utf-8") as source:
        if path.suffix == ".jsonl":
            count = 0
            for number, line in enumerate(source, 1):
                if not line.strip():
                    continue
                try:
                    value = json.loads(line)
                except ValueError as exc:
                    raise ValueError(f"{path.name}:{number}: {exc}") from exc
                count += 1
                yield value
            if not count:
                raise ValueError(f"empty metadata: {path.name}")
        else:
            yield json.load(source)


def build_plan(log_dir: Path) -> list[tuple[Path, Path]]:
    if not log_dir.is_dir():
        raise ValueError(f"not a directory: {log_dir}")
    files = {}
    for path in sorted(log_dir.iterdir()):
        match = LOG_NAME.fullmatch(path.name)
        if not match:
            continue
        if path.is_symlink() or not path.is_file():
            raise ValueError(f"not a regular capture file: {path}")
        datetime.strptime(match['stamp'], "%Y-%m-%d_%H-%M-%S.%f")
        files[path.name] = match

    # Join captures by metadata references and full transaction IDs, never by
    # truncated filename IDs (which can collide across unrelated transactions).
    parents = {name: name for name in files}

    def root(name: str) -> str:
        while parents[name] != name:
            parents[name] = parents[parents[name]]
            name = parents[name]
        return name

    def join(left: str, right: str) -> None:
        parents[root(right)] = root(left)

    ids: dict[str, str] = {}
    # Priority: explicit request start, request event, JSONL filename, filename.
    dates: dict[str, list[tuple[int, str]]] = {}
    missing: list[tuple[str, str]] = []
    referenced: set[str] = set()
    for name, match in files.items():
        kind = match['kind']
        dates[name] = [(3, match['stamp'][:10])]
        if kind.endswith('.bin'):
            continue
        if kind == 'metadata.jsonl':
            dates[name].append((2, match['stamp'][:10]))
        elif kind == 'request_metadata.json':
            dates[name].append((1, match['stamp'][:10]))
        for event in records(log_dir / name):
            if not isinstance(event, dict):
                raise ValueError(f"{name}: metadata must be an object")
            metadata = event.get('metadata', {})
            if not isinstance(metadata, dict):
                raise ValueError(f"{name}: metadata field must be an object")
            transaction_id = metadata.get('id')
            if transaction_id:
                if not isinstance(transaction_id, str):
                    raise ValueError(f"{name}: transaction ID must be a string")
                if transaction_id in ids:
                    join(name, ids[transaction_id])
                ids[transaction_id] = name
            started = timestamp(metadata.get('request_started_at'))
            if started:
                dates[name].append((0, started.date().isoformat()))
            if event.get('stream_type') == 'request' or str(event.get('event', '')).startswith('request_'):
                started = timestamp(event.get('started_at'))
                if started is None and event.get('event') in (None, 'request_started'):
                    started = timestamp(event.get('timestamp'))
                if started:
                    dates[name].append((1, started.date().isoformat()))
            body = event.get('filename')
            if not body and kind != 'metadata.jsonl':
                body = name.replace('_metadata.json', '.bin')
            if body:
                if (not isinstance(body, str) or '/' in body or '\\' in body
                        or not LOG_NAME.fullmatch(body) or not body.endswith('.bin')):
                    raise ValueError(f"{name}: unsafe or unrecognized body filename: {body!r}")
                referenced.add(body)
                if body in files:
                    join(name, body)
                else:
                    missing.append((name, body))

    grouped: dict[str, list[tuple[int, str]]] = {}
    for name in files:
        grouped.setdefault(root(name), []).extend(dates[name])
    days = {}
    for group, candidates in grouped.items():
        priority = min(rank for rank, _ in candidates)
        preferred = {day for rank, day in candidates if rank == priority}
        if priority == 0 and len(preferred) > 1:
            raise ValueError(f"conflicting request start dates for {group}: {sorted(preferred)}")
        days[group] = min(preferred)

    plan = []
    for name in files:
        day = days[root(name)]
        directory = log_dir / day
        destination = directory / name
        if directory.is_symlink() or (directory.exists() and not directory.is_dir()):
            raise ValueError(f"not a real daily directory: {directory}")
        if os.path.lexists(destination):
            raise ValueError(f"destination already exists (will not overwrite): {destination}")
        if files[name]['kind'].endswith('.bin') and name not in referenced:
            print(f"warning: {name}: no metadata reference; using filename date", file=sys.stderr)
        plan.append((log_dir / name, destination))
    for name, body in missing:
        destination = log_dir / days[root(name)] / body
        if destination.is_symlink() or (destination.exists() and not destination.is_file()):
            raise ValueError(f"not a regular body file: {destination}")
        if not destination.exists():
            print(f"warning: {name}: referenced body is missing: {body}", file=sys.stderr)
    # Bodies first: if interrupted, remaining root metadata can still describe
    # bodies already in the daily directory on the next run.
    return sorted(plan, key=lambda pair: (not pair[0].name.endswith('.bin'), pair[0].name))


def move_no_replace(source: Path, destination: Path) -> None:
    # Link/unlink preserves file contents, creation/modified times and permissions,
    # and fails atomically if the destination exists, including on POSIX. Daily
    # folders must be on the same filesystem and support hard links (e.g. NTFS).
    os.link(source, destination)
    try:
        source.unlink()
    except OSError:
        destination.unlink()
        raise


def migrate(log_dir: Path, *, dry_run: bool = False) -> int:
    try:
        plan = build_plan(log_dir)
    except (OSError, ValueError) as exc:
        print(f"error: {exc}; no files moved", file=sys.stderr)
        return 1
    moved = 0
    try:
        for source, destination in plan:
            print(f"{'would move' if dry_run else 'move'} {source.name} -> {destination.parent.name}/{destination.name}")
            if not dry_run:
                destination.parent.mkdir(exist_ok=True)
                move_no_replace(source, destination)
                moved += 1
    except OSError as exc:
        print(f"error after moving {moved} files: {exc}; remaining files left in place", file=sys.stderr)
        return 1
    print(f"summary: {'planned' if dry_run else 'moved'}={len(plan)} files, days={len({dst.parent for _, dst in plan})}")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('log_dir', type=Path, help='parent directory containing flat logs')
    parser.add_argument('--dry-run', action='store_true', help='validate and preview without moving files')
    args = parser.parse_args()
    return migrate(args.log_dir, dry_run=args.dry_run)


if __name__ == '__main__':
    raise SystemExit(main())
