#!/usr/bin/env python3
"""Offline dependency license gate for the quasarank module (stdlib only)."""
import argparse
import json
import re
import subprocess
import sys
from pathlib import Path

GO_ALLOWED = {"MIT", "Apache-2.0", "BSD-2-Clause", "BSD-3-Clause", "ISC", "MPL-2.0", "Public-Domain"}
NPM_ALLOWED = {
    "MIT", "MIT-0", "Apache-2.0", "BSD-2-Clause", "BSD-3-Clause", "ISC", "0BSD",
    "CC0-1.0", "CC-BY-4.0", "MPL-2.0", "BlueOak-1.0.0", "Python-2.0", "Zlib", "Unlicense",
}
GO_FORBIDDEN = (
    "github.com/lib/pq",
    "github.com/spf13/viper",
    "go-keyring",
    "99designs/keyring",
    "lab-" + "are" + "na",
)
# Verified non-code documentation asset notices (never compiled into binaries).
# Keyed by (module_path, filename) -> exact expected file text so any upstream
# content change fails closed; each module must still ship an allowed code license.
GO_NONCODE_ASSET_NOTICES = {
    ("modernc.org/memory", "LICENSE-LOGO"): "https://commons.wikimedia.org/wiki/File:Memory_infra_logo.png",
}
# Exact MPL-2.0 Section 1.12 "Secondary License" definition clause; stripped only
# when MPL-2.0 text is present so full MPL-2.0 files are not misclassified as AGPL
# while any separate copyleft license text still triggers copyleft rejection.
_MPL2_SECONDARY_LICENSE_DEF = (
    "means either the gnu general public license, version 2.0, "
    "the gnu lesser general public license, version 2.1, "
    "the gnu affero general public license, version 3.0, "
    "or any later versions of those licenses."
)
PRERELEASE = re.compile(r"-(alpha|beta|rc|next|canary|dev)", re.IGNORECASE)
LICENSE_FILE = re.compile(r"^(LICENSE|LICENCE|COPYING)", re.IGNORECASE)


def classify(text: str) -> str:
    t = " ".join(text.lower().split())
    scan = t
    if "mozilla public license" in t and "version 2.0" in t:
        scan = scan.replace(_MPL2_SECONDARY_LICENSE_DEF, "")
    if "gnu affero general public license" in scan:
        return "AGPL"
    if "gnu lesser general public license" in scan or "gnu library general public license" in scan:
        return "LGPL"
    if "gnu general public license" in scan:
        return "GPL"
    if "server side public license" in scan:
        return "SSPL"
    if "business source license" in scan:
        return "BUSL"
    if "mozilla public license" in t and "version 2.0" in t:
        return "MPL-2.0"
    if "apache license" in t and "version 2.0" in t:
        return "Apache-2.0"
    if "permission is hereby granted, free of charge" in t:
        return "MIT"
    if "permission to use, copy, modify, and/or distribute this software for any purpose" in t:
        return "ISC"
    if "redistribution and use in source and binary forms" in t:
        if "neither the name" in t or "names of its contributors may be used" in t:
            return "BSD-3-Clause"
        return "BSD-2-Clause"
    if (
        "the author disclaims copyright to this source code" in t
        or (
            "dedicated to the public domain" in t
            and "anyone is free to copy, modify, publish, use, compile, sell, or distribute" in t
        )
    ):
        return "Public-Domain"
    return "UNKNOWN"


_TOKEN = re.compile(r"\(|\)|[^\s()]+")


def spdx_allowed(expr: str, allowed: set) -> bool:
    tokens = _TOKEN.findall(expr or "")
    if not tokens:
        return False
    pos = 0

    def peek():
        return tokens[pos] if pos < len(tokens) else None

    def parse_or():
        nonlocal pos
        value = parse_and()
        while peek() == "OR":
            pos += 1
            rhs = parse_and()
            value = value or rhs
        return value

    def parse_and():
        nonlocal pos
        value = parse_atom()
        while peek() == "AND":
            pos += 1
            rhs = parse_atom()
            value = value and rhs
        return value

    def parse_atom():
        nonlocal pos
        tok = peek()
        if tok is None or tok in (")", "AND", "OR", "WITH"):
            raise ValueError("unexpected token")
        pos += 1
        if tok == "(":
            value = parse_or()
            if peek() != ")":
                raise ValueError("unbalanced")
            pos += 1
            return value
        value = tok in allowed
        if peek() == "WITH":
            pos += 1
            if peek() is None or peek() in ("(", ")", "AND", "OR", "WITH"):
                raise ValueError("bad exception")
            pos += 1
        return value

    try:
        result = parse_or()
    except ValueError:
        return False
    return result if pos == len(tokens) else False


def _escape(s: str) -> str:
    return re.sub(r"[A-Z]", lambda m: "!" + m.group(0).lower(), s)


def _parse_go_mod(text: str):
    mods, replaces = [], []
    in_require = in_replace = False
    for raw in text.splitlines():
        line = raw.split("//", 1)[0].strip()
        if not line:
            continue
        if in_require or in_replace:
            if line == ")":
                in_require = in_replace = False
            elif in_require:
                parts = line.split()
                if len(parts) >= 2:
                    mods.append((parts[0], parts[1]))
            else:
                replaces.append(line)
            continue
        if line.startswith("require"):
            rest = line[len("require"):].strip()
            if rest == "(":
                in_require = True
            else:
                parts = rest.split()
                if len(parts) >= 2:
                    mods.append((parts[0], parts[1]))
        elif line.startswith("replace"):
            rest = line[len("replace"):].strip()
            if rest == "(":
                in_replace = True
            else:
                replaces.append(rest)
    return mods, replaces


def _check_go(root: Path, gomodcache: Path, out: list) -> int:
    gomod = root / "go.mod"
    try:
        text = gomod.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as exc:
        out.append(f"go.mod: [license-go] cannot read go.mod: {exc.__class__.__name__}")
        return 0
    mods, replaces = _parse_go_mod(text)
    for rep in replaces:
        out.append(f"go.mod: [license-go] replace directive is not allowed: {rep}")
    for path, version in mods:
        for token in GO_FORBIDDEN:
            if token in path:
                out.append(f"go.mod: [gomod-forbidden] forbidden module {path}")
        mdir = gomodcache / (_escape(path) + "@" + _escape(version))
        if not mdir.is_dir():
            out.append(f"go.mod: [license-go] {path}@{version} not in module cache; run go mod download")
            continue
        try:
            files = sorted(p for p in mdir.iterdir() if p.is_file() and LICENSE_FILE.match(p.name))
        except OSError as exc:
            out.append(f"go.mod: [license-go] {path}@{version} unreadable: {exc.__class__.__name__}")
            continue
        if not files:
            out.append(f"go.mod: [license-go] {path}@{version} has no license file")
            continue
        code_license_seen = False
        for f in files:
            try:
                content = f.read_text(encoding="utf-8", errors="replace")
            except OSError as exc:
                code_license_seen = True
                out.append(f"go.mod: [license-go] {path}@{version} {f.name} unreadable: {exc.__class__.__name__}")
                continue
            expected_notice = GO_NONCODE_ASSET_NOTICES.get((path, f.name))
            if expected_notice is not None and content.strip() == expected_notice:
                continue
            code_license_seen = True
            kind = classify(content)
            if kind not in GO_ALLOWED:
                out.append(f"go.mod: [license-go] {path}@{version} {f.name} is {kind}")
        if not code_license_seen:
            out.append(f"go.mod: [license-go] {path}@{version} has no license file")
    return len(mods)


def _load_json_object(path: Path, rel: str, out: list):
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, ValueError) as exc:
        out.append(f"{rel}: [license-npm] cannot read {rel}: {exc.__class__.__name__}")
        return None
    if not isinstance(data, dict):
        out.append(f"{rel}: [license-npm] {rel} must hold a JSON object")
        return None
    return data


def _check_npm(root: Path, out: list) -> int:
    count = 0
    data = _load_json_object(root / "web" / "package.json", "web/package.json", out)
    if data is not None:
        for section in ("dependencies", "devDependencies", "optionalDependencies", "peerDependencies"):
            deps = data.get(section)
            if deps is None:
                continue
            if not isinstance(deps, dict):
                out.append(f"web/package.json: [license-npm] {section} must be an object")
                continue
            for name, spec in sorted(deps.items()):
                if PRERELEASE.search(str(spec)):
                    out.append(f"web/package.json: [npm-prerelease] {name} {spec}")
    data = _load_json_object(root / "web" / "package-lock.json", "web/package-lock.json", out)
    if data is not None:
        packages = data.get("packages")
        if not isinstance(packages, dict):
            out.append("web/package-lock.json: [license-npm] packages must be an object")
            return count
        for key, entry in sorted(packages.items()):
            if key == "":
                continue
            count += 1
            lic = entry.get("license") if isinstance(entry, dict) else None
            if not isinstance(lic, str) or not spdx_allowed(lic, NPM_ALLOWED):
                out.append(f"web/package-lock.json: [license-npm] {key} license {lic!r} is not allowed")
    return count


def check(root: Path, gomodcache: Path):
    root, gomodcache = Path(root), Path(gomodcache)
    violations: list = []
    lic = root / "LICENSE"
    if not lic.is_file():
        violations.append("LICENSE: [license-root] missing")
    else:
        try:
            kind = classify(lic.read_text(encoding="utf-8", errors="replace"))
        except OSError as exc:
            kind = exc.__class__.__name__
        if kind != "MIT":
            violations.append("LICENSE: [license-root] root license must be MIT")
    go_count = _check_go(root, gomodcache, violations)
    npm_count = _check_npm(root, violations)
    return {"go_modules": go_count, "npm_packages": npm_count}, sorted(violations)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    parser.add_argument("--gomodcache", default=None)
    args = parser.parse_args(argv)
    cache = args.gomodcache
    if cache is None:
        try:
            cache = subprocess.run(["go", "env", "GOMODCACHE"], check=True, capture_output=True,
                                   text=True, cwd=args.root).stdout.strip()
        except (OSError, subprocess.SubprocessError) as exc:
            print(f"go.mod: [license-go] cannot determine GOMODCACHE: {exc.__class__.__name__}")
            print("license-check: FAIL (1 violations)")
            return 1
    summary, violations = check(Path(args.root), Path(cache))
    if violations:
        for v in violations:
            print(v)
        print(f"license-check: FAIL ({len(violations)} violations)")
        return 1
    print(f"license-check: PASS (go modules: {summary['go_modules']}, npm packages: {summary['npm_packages']})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
