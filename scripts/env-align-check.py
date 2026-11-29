#!/usr/bin/env python3
"""Fail when .env.local declares keys outside .env.example (standard library only).

Violations name only <file>:<line> and key names, never values.
"""
from __future__ import annotations

import argparse
import errno
import os
import re
import stat
import sys
from pathlib import Path

ACTIVE = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=")
COMMENTED = re.compile(r"^\s*#\s*([A-Z][A-Z0-9_]*)=")
UNDECLARED = "undeclared key {key}; declare in .env.example first (only canonical QUASARANK_* keys are supported)"


def _lines(text: str) -> list[str]:
    return text.removeprefix("\ufeff").splitlines()


def declared_keys(text: str, name: str) -> tuple[set[str], list[str]]:
    keys: set[str] = set()
    first: dict[str, int] = {}
    violations: list[str] = []
    for no, line in enumerate(_lines(text), 1):
        m = ACTIVE.match(line) or COMMENTED.match(line)
        if not m:
            continue
        key = m.group(1)
        if key in first:
            violations.append(f"{name}:{no}: duplicate key {key} (first declared on line {first[key]})")
        else:
            first[key] = no
        if not key.startswith("QUASARANK_"):
            violations.append(f"{name}:{no}: non-canonical key {key}; template keys must start with QUASARANK_")
        keys.add(key)
    return keys, violations


def check_env_local(path: Path, declared: set[str]) -> list[str]:
    try:
        lst = os.lstat(path)
    except OSError as e:
        return [f"{path}: unreadable ({e.strerror})"]
    if stat.S_ISLNK(lst.st_mode):
        return [f"{path}: must be a regular file, not a symlink"]
    if not stat.S_ISREG(lst.st_mode):
        return [f"{path}: must be a regular file"]
    violations: list[str] = []
    if os.name == "posix":
        flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
        try:
            fd = os.open(path, flags)
        except OSError as e:
            if e.errno == errno.ELOOP:
                return [f"{path}: must be a regular file, not a symlink"]
            if e.errno == errno.EISDIR:
                return [f"{path}: must be a regular file"]
            if stat.S_IMODE(lst.st_mode) != 0o600:
                violations.append(f"{path}: mode 0{stat.S_IMODE(lst.st_mode):o}, want 0600")
            return violations + [f"{path}: unreadable ({e.strerror})"]
        try:
            st = os.fstat(fd)
        except OSError as e:
            os.close(fd)
            return violations + [f"{path}: unreadable ({e.strerror})"]
        if not stat.S_ISREG(st.st_mode):
            os.close(fd)
            return [f"{path}: must be a regular file"]
        if stat.S_IMODE(st.st_mode) != 0o600:
            violations.append(f"{path}: mode 0{stat.S_IMODE(st.st_mode):o}, want 0600")
        try:
            with os.fdopen(fd, "rb") as f:
                raw = f.read()
        except OSError as e:
            return violations + [f"{path}: unreadable ({e.strerror})"]
    else:
        try:
            raw = Path(path).read_bytes()
        except OSError as e:
            return violations + [f"{path}: unreadable ({e.strerror})"]
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return violations + [f"{path}: not valid UTF-8"]
    active_first: dict[str, int] = {}
    for no, line in enumerate(_lines(text), 1):
        stripped = line.strip()
        m = ACTIVE.match(line)
        if m:
            key = m.group(1)
            if key in active_first:
                violations.append(f"{path}:{no}: duplicate key {key} (first declared on line {active_first[key]})")
            else:
                active_first[key] = no
        else:
            m = COMMENTED.match(line)
            if not m:
                if stripped and not stripped.startswith("#"):
                    violations.append(f"{path}:{no}: not a KEY=VALUE assignment")
                continue
            key = m.group(1)
        if key not in declared:
            violations.append(f"{path}:{no}: " + UNDECLARED.format(key=key))
    return violations


def main(argv: list[str] | None = None) -> int:
    here = Path(__file__).resolve().parent
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--example", type=Path, default=here.parent / ".env.example")
    ap.add_argument("--env-file", type=Path, default=here.parent / ".env.local")
    args = ap.parse_args(argv)

    violations: list[str] = []
    declared: set[str] = set()
    try:
        example_text = args.example.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError):
        violations.append(f"{args.example}: missing .env.example")
    else:
        declared, found = declared_keys(example_text, str(args.example))
        violations.extend(found)

    has_local = os.path.lexists(args.env_file)
    if has_local and not any("missing .env.example" in v for v in violations):
        violations.extend(check_env_local(args.env_file, declared))

    if violations:
        for v in violations:
            print(v)
        print(f"env-align-check: FAIL ({len(violations)} violations)")
        return 1
    if has_local:
        print("env-align-check: PASS (.env.local aligned with .env.example)")
    else:
        print("env-align-check: PASS (.env.example self-consistent; no .env.local)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
