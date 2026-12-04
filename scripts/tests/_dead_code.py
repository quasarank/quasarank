"""Dead-code allowlist check (standard library only, offline).

The allowlist (scripts/dead-code-allowlist.txt) names the identifiers that the
Go `deadcode ./...` tool reports as unreachable but that stay on purpose. Each
line is `<scope>:<identifier>  # <reason>`:

- `<scope>` is a package directory relative to the module root, for example
  `internal/infra/netguard`. A scope ending in `/...` covers that directory and
  every directory below it, and then the identifier must be `*`.
- `<identifier>` is the name exactly as `deadcode` prints it (`Name` or
  `Type.Method`).
- `<reason>` is one of REASONS.

This module never runs the Go toolchain. To check a live tree, save the tool
output and pipe it in from the module root:

    deadcode ./... > dead.txt
    python3 scripts/tests/_dead_code.py < dead.txt
"""
import re
import sys
from collections import namedtuple
from pathlib import Path, PurePosixPath

ALLOWLIST_PATH = Path(__file__).resolve().parent.parent / "dead-code-allowlist.txt"
REASONS = ("test seam", "consumed by plan", "public contract", "owner-kept")

LINE_RE = re.compile(r"^\S+:\S+\s+# \S.*$")
_ENTRY_RE = re.compile(r"^(?P<scope>[^\s:]+):(?P<ident>\S+)\s+# (?P<reason>\S.*?)\s*$")
_DEAD_RE = re.compile(
    r"^(?P<file>\S+\.go):\d+:\d+: " + "unreachable" + r" func: (?P<name>\S+)\s*$"
)
_RECURSIVE = "/..."
_WILDCARD = "*"

Entry = namedtuple("Entry", "scope ident reason lineno")
Entry.key = property(lambda self: f"{self.scope}:{self.ident}")
CheckResult = namedtuple("CheckResult", "unlisted stale")
CheckResult.ok = property(lambda self: not self.unlisted and not self.stale)


def parse_dead(text):
    """Return (package_dir, name) pairs from `deadcode` output, in order."""
    out = []
    for line in text.splitlines():
        m = _DEAD_RE.match(line.strip())
        if m:
            out.append((PurePosixPath(m.group("file")).parent.as_posix(), m.group("name")))
    return out


def parse_allowlist(text):
    """Return the well-formed entries of an allowlist; malformed lines are skipped."""
    out = []
    for lineno, line in enumerate(text.splitlines(), 1):
        m = _ENTRY_RE.match(line)
        if m and LINE_RE.match(line):
            out.append(Entry(m.group("scope"), m.group("ident"), m.group("reason"), lineno))
    return out


def validate_allowlist(text):
    """Return human-readable problems: format, scope/wildcard shape, reason, duplicates."""
    problems = []
    seen = {}
    for lineno, line in enumerate(text.splitlines(), 1):
        if not line.strip():
            continue
        m = _ENTRY_RE.match(line)
        if not LINE_RE.match(line) or not m:
            problems.append(f"line {lineno}: not '<scope>:<identifier>  # <reason>': {line!r}")
            continue
        scope, ident, reason = m.group("scope"), m.group("ident"), m.group("reason")
        if (ident == _WILDCARD) != scope.endswith(_RECURSIVE):
            problems.append(f"line {lineno}: '*' goes with a '/...' scope and only there: {line!r}")
        if reason not in REASONS:
            problems.append(f"line {lineno}: reason {reason!r} is not one of {', '.join(REASONS)}")
        key = f"{scope}:{ident}"
        if key in seen:
            problems.append(f"line {lineno}: duplicate of line {seen[key]}: {key}")
        else:
            seen[key] = lineno
    return problems


def _covers(entry, pkg, name):
    if entry.scope.endswith(_RECURSIVE):
        root = entry.scope[: -len(_RECURSIVE)]
        return pkg == root or pkg.startswith(root + "/")
    return entry.scope == pkg and entry.ident == name


def check(dead_text, allow_text):
    """Compare `deadcode` output with an allowlist.

    unlisted: `<package_dir>:<name>` for every unreachable func no entry covers.
    stale: the key of every entry that covers no unreachable func.
    """
    entries = parse_allowlist(allow_text)
    used = set()
    unlisted = []
    for pkg, name in parse_dead(dead_text):
        hits = [e.key for e in entries if _covers(e, pkg, name)]
        if hits:
            used.update(hits)
        else:
            unlisted.append(f"{pkg}:{name}")
    stale = [e.key for e in entries if e.key not in used]
    return CheckResult(sorted(set(unlisted)), stale)


def main():
    allow_text = ALLOWLIST_PATH.read_text(encoding="utf-8")
    problems = validate_allowlist(allow_text)
    result = check(sys.stdin.read(), allow_text)
    for p in problems:
        print(f"invalid: {p}")
    for key in result.unlisted:
        print(f"unlisted: {key}")
    for key in result.stale:
        print(f"stale: {key}")
    if problems or not result.ok:
        return 1
    print("dead-code-allowlist: PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())
