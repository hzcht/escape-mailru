#!/usr/bin/env python3
"""Validate commit messages against Conventional Commits 1.0.0.

Used by the commit-msg hook (single message file) and by CI (``--range``).
Only the standard library is required.
"""

from __future__ import annotations

import argparse
import re
import subprocess
import sys
from pathlib import Path

TYPES = (
    "feat",
    "fix",
    "docs",
    "style",
    "refactor",
    "perf",
    "test",
    "build",
    "ci",
    "chore",
    "revert",
)

HEADER_RE = re.compile(
    r"^(?P<type>[a-z]+)(?:\((?P<scope>[a-z0-9][a-z0-9._/-]*)\))?"
    r"(?P<breaking>!)?: (?P<description>.+)$"
)
MAX_HEADER_LENGTH = 100
ZERO_SHA_PREFIX = "0" * 40
FIXUP_PREFIXES = ("fixup! ", "squash! ", "amend! ")
SCISSORS = "# ------------------------ >8 ------------------------"


def clean_message(raw: str) -> str:
    """Strip git comment lines and the scissors section, then outer blank lines."""
    lines = raw.splitlines()
    kept = []
    for line in lines:
        if line == SCISSORS:
            break
        if line.startswith("#"):
            continue
        kept.append(line)
    while kept and not kept[0].strip():
        kept.pop(0)
    while kept and not kept[-1].strip():
        kept.pop()
    return "\n".join(kept)


def validate_message(message: str, *, allow_fixup: bool = False) -> list[str]:
    """Return a list of Conventional Commits violations; empty means valid."""
    text = clean_message(message)
    if not text:
        return ["commit message is empty"]

    lines = text.splitlines()
    header = lines[0]
    if header.startswith("Merge "):
        return []
    if allow_fixup and header.startswith(FIXUP_PREFIXES):
        return []

    errors: list[str] = []
    if len(header) > MAX_HEADER_LENGTH:
        errors.append(
            f"header is {len(header)} characters (maximum {MAX_HEADER_LENGTH})"
        )

    match = HEADER_RE.match(header)
    if match is None:
        errors.append(
            "header must be '<type>(<scope>)!: <description>' with a lowercase "
            f"type from: {', '.join(TYPES)}"
        )
        return errors

    if match.group("type") not in TYPES:
        errors.append(f"unknown type {match.group('type')!r}")
    description = match.group("description")
    if description != description.rstrip():
        errors.append("description has trailing whitespace")
    if description.endswith("."):
        errors.append("description must not end with a period")

    if len(lines) > 1 and lines[1].strip():
        errors.append("body must be separated from the header by a blank line")
    return errors


def normalize_range(revspec: str) -> str | None:
    """Return a usable git revision range, or None when there is nothing to check.

    GitHub sends an all-zero SHA for pushes that create or delete a ref.
    """
    if ".." not in revspec:
        return revspec
    left, right = revspec.split("..", 1)
    right = right.lstrip(".")
    if right == ZERO_SHA_PREFIX:
        return None
    if left == ZERO_SHA_PREFIX:
        return right
    return f"{left}..{right}"


def validate_range(
    revspec: str, *, allow_fixup: bool = False, cwd: str | None = None
) -> tuple[int, list[tuple[str, str, list[str]]]]:
    """Validate every non-merge commit in revspec.

    Returns (checked_count, failures) where each failure is (sha, header, errors).
    """
    resolved = normalize_range(revspec)
    if resolved is None:
        return 0, []
    proc = subprocess.run(
        ["git", "log", "--no-merges", "--format=%H%x00%B%x1e", resolved],
        cwd=cwd,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(proc.stderr.strip() or f"git log failed for {revspec}")

    checked = 0
    failures: list[tuple[str, str, list[str]]] = []
    for record in proc.stdout.split("\x1e"):
        record = record.lstrip("\n")
        if not record.strip():
            continue
        sha, _, body = record.partition("\x00")
        if not sha:
            continue
        checked += 1
        errors = validate_message(body, allow_fixup=allow_fixup)
        if errors:
            header = body.strip().splitlines()[0] if body.strip() else ""
            failures.append((sha.strip(), header, errors))
    return checked, failures


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Check commit messages against Conventional Commits 1.0.0."
    )
    parser.add_argument(
        "message_file",
        nargs="?",
        help="commit message file (used by the commit-msg hook)",
    )
    parser.add_argument(
        "--range",
        dest="rev_range",
        help="git revision range, e.g. origin/main..HEAD or BEFORE..AFTER",
    )
    parser.add_argument(
        "--allow-fixup",
        action="store_true",
        help="accept local autosquash fixup!/squash!/amend! commits",
    )
    args = parser.parse_args(argv)

    if bool(args.message_file) == bool(args.rev_range):
        parser.error("pass exactly one of message_file or --range")

    if args.message_file:
        raw = Path(args.message_file).read_text(encoding="utf-8", errors="replace")
        errors = validate_message(raw, allow_fixup=args.allow_fixup)
        for error in errors:
            print(f"commit-msg: {error}", file=sys.stderr)
        return 1 if errors else 0

    try:
        checked, failures = validate_range(args.rev_range, allow_fixup=args.allow_fixup)
    except RuntimeError as exc:
        print(f"check_commit_msg: {exc}", file=sys.stderr)
        return 1
    if failures:
        for sha, header, errors in failures:
            print(f"{sha[:12]} {header}", file=sys.stderr)
            for error in errors:
                print(f"  - {error}", file=sys.stderr)
        print(
            f"{len(failures)} of {checked} commit message(s) violate Conventional Commits",
            file=sys.stderr,
        )
        return 1
    print(f"OK: {checked} commit message(s) match Conventional Commits")
    return 0


if __name__ == "__main__":
    sys.exit(main())
