#!/usr/bin/env python3
"""Offline audit of the compiled single-file widget bundle (spec 5.1 and 8.2).

The widget runs under `connect-src 'self'` on /e/{token} and under an MCP Apps
CSP with empty connect and resource domain lists, so the built
internal/ui/widget/index.html must load nothing from another origin.

A URL is a finding only in a loading context: an src=, href=, action=,
poster= or srcset= attribute, a CSS @import or url(), or a fetch(), import(),
new WebSocket(), new EventSource(), new Worker() or sendBeacon() call. Inert
strings are allowed: the React error-decoder prefix (concatenated with an
error code, never loaded) and the XML namespace URIs passed to
createElementNS. Standard library only; no network.

Usage: widget-bundle-audit.py <path-to-index.html>
Prints one line per finding and exits 1 on any finding, else exits 0 silently.
"""
import re
import sys
from pathlib import Path

_SCHEME = r"(?:https?|wss?)://"
_URL = _SCHEME + r"[^\s\"'`<>()\\]+"

# Each pattern captures the URL in group "url". The context label is the key.
_PATTERNS = (
    ("src=", r"\bsrc\s*=\s*[\"']?\s*(?P<url>" + _URL + ")"),
    ("href=", r"\bhref\s*=\s*[\"']?\s*(?P<url>" + _URL + ")"),
    ("action=", r"\baction\s*=\s*[\"']?\s*(?P<url>" + _URL + ")"),
    ("poster=", r"\bposter\s*=\s*[\"']?\s*(?P<url>" + _URL + ")"),
    ("srcset=", r"\bsrcset\s*=\s*[\"']?[^\"'>]*?(?P<url>" + _URL + ")"),
    ("@import", r"@import\s+(?:url\(\s*)?[\"']?\s*(?P<url>" + _URL + ")"),
    ("url(", r"(?<![\w$])url\(\s*[\"']?\s*(?P<url>" + _URL + ")"),
    ("fetch(", r"\bfetch\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
    ("import(", r"\bimport\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
    ("new WebSocket(", r"\bnew\s+WebSocket\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
    ("new EventSource(", r"\bnew\s+EventSource\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
    ("new Worker(", r"\bnew\s+Worker\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
    ("sendBeacon(", r"\bsendBeacon\(\s*[\"'`]\s*(?P<url>" + _URL + ")"),
)
_COMPILED = tuple((label, re.compile(pattern, re.IGNORECASE)) for label, pattern in _PATTERNS)

# Exact inert strings that never load anything. Matching is exact, so any
# longer URL that merely starts with one of these is still a finding.
ALLOWED_URLS = frozenset(
    {
        "https://react.dev/errors/",
        "http://www.w3.org/2000/svg",
        "http://www.w3.org/1999/xhtml",
        "http://www.w3.org/1999/xlink",
        "http://www.w3.org/1998/Math/MathML",
        "http://www.w3.org/XML/1998/namespace",
        "http://www.w3.org/2000/xmlns/",
    }
)


def find_external_urls(html: str) -> list[tuple[int, str, str]]:
    """Returns (line, context, url) for every external URL in a loading
    context, ordered by position. A URL matched by two contexts (for example
    @import url(...)) is reported once, under the first context listed."""
    seen: dict[int, tuple[str, str]] = {}
    for label, regex in _COMPILED:
        for match in regex.finditer(html):
            url = match.group("url")
            if url in ALLOWED_URLS:
                continue
            start = match.start("url")
            if start not in seen:
                seen[start] = (label, url)
    findings = []
    for start in sorted(seen):
        label, url = seen[start]
        line = html.count("\n", 0, start) + 1
        findings.append((line, label, url))
    return findings


def main(argv: list[str]) -> int:
    if len(argv) != 1:
        print("usage: widget-bundle-audit.py <path-to-index.html>", file=sys.stderr)
        return 2
    path = Path(argv[0])
    try:
        html = path.read_text(encoding="utf-8")
    except OSError as err:
        print(f"widget-bundle-audit: cannot read {path}: {err.strerror}", file=sys.stderr)
        return 2
    findings = find_external_urls(html)
    for line, label, url in findings:
        print(f"{path}:{line}: [{label}] external URL {url}")
    return 1 if findings else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
