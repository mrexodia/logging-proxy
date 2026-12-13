#!/usr/bin/env python3
"""Move flat captures into daily directories. Stop the proxy before running.

Metadata and bodies are not rewritten. Existing daily directories are not scanned.
All inputs and destinations are validated before any files are moved.
"""

from __future__ import annotations

import argparse
from array import array
from collections import Counter
from dataclasses import dataclass
import json
import os
import re
import sys
import time
from datetime import datetime
from pathlib import Path
from typing import Any

LOG_NAME = re.compile(
    r"^(?P<stamp>\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}\.\d{3})_"
    r"(?P<id>.+)_(?P<kind>request\.bin|response\.bin|"
    r"request_metadata\.json|response_metadata\.json|metadata\.jsonl)$"
)


class Reporter:
    def __init__(self, *, progress: bool = False, summary_only: bool = False):
        self.progress = progress
        self.summary_only = summary_only
        self.started = self.last = time.monotonic()
        self.warnings = 0

    def update(self, phase: str, count: int, *, force: bool = False) -> None:
        if not self.progress or (not force and count % 2048):
            return
        now = time.monotonic()
        if force or now - self.last >= 2:
            print(f"[{now - self.started:.1f}s] {phase}: {count:,}", file=sys.stderr, flush=True)
            self.last = now

    def warning(self, message: str) -> None:
        self.warnings += 1
        if not self.summary_only or self.warnings <= 20:
            print(f"warning: {message}", file=sys.stderr)
        elif self.warnings == 21:
            print("warning: further warnings suppressed (--summary-only)", file=sys.stderr)


@dataclass
class MigrationPlan:
    # Store only names and shared day strings, not two Path objects per file.
    log_dir: Path
    entries: list[tuple[str, str]]

    def __len__(self):
        return len(self.entries)

    def __iter__(self):
        for name, day in self.entries:
            yield self.log_dir / name, self.log_dir / day / name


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


def build_plan(log_dir: Path, *, reporter: Reporter | None = None) -> MigrationPlan:
    reporter = reporter or Reporter()
    if not log_dir.is_dir():
        raise ValueError(f"not a directory: {log_dir}")
    names: list[str] = []
    files: dict[str, int] = {}
    days: list[str] = []
    priorities = bytearray()
    day_pool: dict[str, str] = {}

    def shared_day(day: str) -> str:
        return day_pool.setdefault(day, day)

    reporter.update("scanning directory entries", 0, force=True)
    # DirEntry uses the directory's file type information where available;
    # Path.is_symlink/is_file would issue separate stat calls for every file.
    with os.scandir(log_dir) as entries:
        for count, entry in enumerate(entries, 1):
            reporter.update("scanning directory entries", count)
            match = LOG_NAME.fullmatch(entry.name)
            if not match:
                continue
            if not entry.is_file(follow_symlinks=False):
                raise ValueError(f"not a regular capture file: {entry.path}")
            stamp = match['stamp']
            # The regex fixes the shape; fromisoformat validates the calendar
            # and clock fields without strptime's per-file format overhead.
            datetime.fromisoformat(stamp[:10] + 'T' + stamp[11:].replace('-', ':'))
            files[entry.name] = len(names)
            names.append(entry.name)
            days.append(shared_day(stamp[:10]))
            kind = match['kind']
            priorities.append(2 if kind == 'metadata.jsonl' else
                              1 if kind == 'request_metadata.json' else 3)
    reporter.update("capture files found", len(names), force=True)

    # Compact integer union-find instead of dictionaries of regex matches,
    # per-file candidate lists, and duplicate grouped candidate lists.
    parents = array('q', range(len(names)))
    sizes = array('q', [1]) * len(names)
    referenced = bytearray(len(names))

    def root(index: int) -> int:
        while parents[index] != index:
            parents[index] = parents[parents[index]]
            index = parents[index]
        return index

    def candidate(index: int, priority: int, day: str) -> None:
        index = root(index)
        if priority < priorities[index]:
            priorities[index] = priority
            days[index] = shared_day(day)
        elif priority == priorities[index]:
            if priority == 0 and day != days[index]:
                raise ValueError(f"conflicting request start dates for {names[index]}: "
                                 f"{sorted([day, days[index]])}")
            days[index] = shared_day(min(day, days[index]))

    def join(left: int, right: int) -> None:
        left, right = root(left), root(right)
        if left == right:
            return
        if sizes[left] < sizes[right]:
            left, right = right, left
        candidate(left, priorities[right], days[right])
        parents[right] = left
        sizes[left] += sizes[right]

    # Join only by metadata references and FULL transaction IDs, never by
    # truncated filename IDs (which can collide across unrelated transactions).
    ids: dict[str, int] = {}
    missing: set[tuple[int, str]] = set()
    metadata_count = 0
    reporter.update("reading metadata files", 0, force=True)
    for index, name in enumerate(names):
        if name.endswith('.bin'):
            continue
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
                    join(index, ids[transaction_id])
                ids[transaction_id] = index
            started = timestamp(metadata.get('request_started_at'))
            if started:
                candidate(index, 0, started.date().isoformat())
            if event.get('stream_type') == 'request' or str(event.get('event', '')).startswith('request_'):
                started = timestamp(event.get('started_at'))
                if started is None and event.get('event') in (None, 'request_started'):
                    started = timestamp(event.get('timestamp'))
                if started:
                    candidate(index, 1, started.date().isoformat())
            body = event.get('filename')
            if not body and not name.endswith('.jsonl'):
                body = name.replace('_metadata.json', '.bin')
            if body:
                if (not isinstance(body, str) or '/' in body or '\\' in body
                        or not LOG_NAME.fullmatch(body) or not body.endswith('.bin')):
                    raise ValueError(f"{name}: unsafe or unrecognized body filename: {body!r}")
                body_index = files.get(body)
                if body_index is not None:
                    referenced[body_index] = 1
                    join(index, body_index)
                else:
                    missing.add((index, body))
        metadata_count += 1
        reporter.update("metadata files read", metadata_count)
    reporter.update("metadata files read", metadata_count, force=True)
    del ids, files, sizes

    # Validate each daily directory once. If it does not exist, none of its
    # destinations can exist. The proxy must remain stopped during migration;
    # move_no_replace still refuses overwrites if a destination later appears.
    directories: dict[str, tuple[Path, bool]] = {}

    def directory_for(day: str) -> tuple[Path, bool]:
        if day not in directories:
            directory = log_dir / day
            if directory.is_symlink() or (directory.exists() and not directory.is_dir()):
                raise ValueError(f"not a real daily directory: {directory}")
            directories[day] = directory, directory.exists()
        return directories[day]

    plan = []
    reporter.update("validating destinations", 0, force=True)
    for index, name in enumerate(names):
        day = days[root(index)]
        directory, exists = directory_for(day)
        if exists and os.path.lexists(directory / name):
            raise ValueError(f"destination already exists (will not overwrite): {directory / name}")
        if name.endswith('.bin') and not referenced[index]:
            reporter.warning(f"{name}: no metadata reference; using filename date")
        plan.append((name, day))
        reporter.update("destinations validated", index + 1)
    for index, body in missing:
        directory, exists = directory_for(days[root(index)])
        destination = directory / body
        if exists:
            if destination.is_symlink() or (destination.exists() and not destination.is_file()):
                raise ValueError(f"not a regular body file: {destination}")
            if destination.exists():
                continue
        reporter.warning(f"{names[index]}: referenced body is missing: {body}")
    reporter.update("destinations validated", len(plan), force=True)
    # Bodies first: interrupted runs can still resolve moved bodies from the
    # remaining root metadata. Sort once, using names rather than Path objects.
    reporter.update("sorting planned files", len(plan), force=True)
    plan.sort(key=lambda pair: (not pair[0].endswith('.bin'), pair[0]))
    reporter.update("plan ready", len(plan), force=True)
    return MigrationPlan(log_dir, plan)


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


def migrate(log_dir: Path, *, dry_run: bool = False, summary_only: bool = False,
            progress: bool = False) -> int:
    reporter = Reporter(progress=progress, summary_only=summary_only)
    try:
        plan = build_plan(log_dir, reporter=reporter)
    except (OSError, ValueError) as exc:
        print(f"error: {exc}; no files moved", file=sys.stderr)
        return 1
    moved = 0
    created: set[str] = set()
    try:
        # A summary-only dry run needs no per-file Path allocation or output.
        if not (dry_run and summary_only):
            for name, day in plan.entries:
                if not summary_only:
                    print(f"{'would move' if dry_run else 'move'} {name} -> {day}/{name}")
                if not dry_run:
                    directory = log_dir / day
                    if day not in created:
                        directory.mkdir(exist_ok=True)
                        created.add(day)
                    move_no_replace(log_dir / name, directory / name)
                    moved += 1
                    reporter.update("files moved", moved)
    except OSError as exc:
        print(f"error after moving {moved} files: {exc}; remaining files left in place", file=sys.stderr)
        return 1
    counts = Counter(day for _, day in plan.entries)
    if summary_only:
        for day, count in sorted(counts.items()):
            print(f"{day}: {count} files")
    print(f"summary: {'planned' if dry_run else 'moved'}={len(plan)} files, "
          f"days={len(counts)}, warnings={reporter.warnings}")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('log_dir', type=Path, help='parent directory containing flat logs')
    parser.add_argument('--dry-run', action='store_true', help='validate and preview without moving files')
    parser.add_argument('--summary-only', action='store_true',
                        help='show per-day counts instead of every move; limit warning details to 20')
    parser.add_argument('--no-progress', action='store_true', help='disable progress updates on stderr')
    args = parser.parse_args()
    return migrate(args.log_dir, dry_run=args.dry_run, summary_only=args.summary_only,
                   progress=not args.no_progress)


if __name__ == '__main__':
    raise SystemExit(main())
