#!/usr/bin/env python3
"""Print release notes for a tag (vX.Y.Z or X.Y.Z): the docs hub header, then its CHANGELOG.md section."""
import argparse
import re
import sys
from pathlib import Path

VERSION_RE = re.compile(r"\d+\.\d+\.\d+")
DEFAULT_CHANGELOG = Path(__file__).resolve().parent.parent / "CHANGELOG.md"
DOCS_HEADER = "Documentation & Deployment Guide: https://quasarank.com/docs"


def extract(changelog_text: str, version: str) -> str:
    if not VERSION_RE.fullmatch(version):
        raise ValueError(f"version {version!r} is not X.Y.Z")
    lines = changelog_text.splitlines()
    head = re.compile(r"^##\s+\[" + re.escape(version) + r"\]")
    start = next((i for i, line in enumerate(lines) if head.match(line)), None)
    if start is None:
        raise ValueError(f"CHANGELOG has no section for {version}")
    body = []
    for line in lines[start + 1:]:
        if line.startswith("## ["):
            break
        body.append(line)
    text = "\n".join(body).strip()
    if not text:
        raise ValueError(f"CHANGELOG section for {version} is empty")
    return text


def render(changelog_text: str, version: str) -> str:
    return DOCS_HEADER + "\n\n" + extract(changelog_text, version)


def main(argv) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    parser.add_argument("--changelog", default=str(DEFAULT_CHANGELOG))
    try:
        args = parser.parse_args(argv)
    except SystemExit as exc:
        return 1 if exc.code else 0
    version = args.tag[1:] if args.tag.startswith("v") else args.tag
    try:
        text = Path(args.changelog).read_text(encoding="utf-8")
        notes = render(text, version)
    except (ValueError, OSError) as exc:
        print(f"release-notes: {exc}", file=sys.stderr)
        return 1
    print(notes)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
