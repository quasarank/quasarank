#!/usr/bin/env python3
"""Clean-room scan for the Quasarank source tree (standard library only).

Every rule token is assembled from fragments so that this file passes its own
scan. The scripts directory gets no exemption.
"""
import argparse
import os
import re
import stat
import sys
from pathlib import Path


def _alt(*tokens, flags=0):
    return re.compile("|".join(re.escape(t) for t in tokens), flags)


_B = r"(?:^|[^A-Za-z0-9._-])"

INTERNAL_REF = _alt(
    "lab-" + "are" + "na",
    "apps/" + "are" + "na",
    "quasar" + "-eco",
    "ARE" + "NA_",
    "71" + "-qsr",
    "quasar" + "-ws",
    "qsr" + "_rd_lab",
    "shared" + "-postgres",
    "lab" + "_dev",
)
# Cloud domains (substring) and the internal harness name (whole word), case-insensitive.
INTERNAL_REF_CI = re.compile(
    re.escape("quasarank" + ".com")
    + "|" + re.escape("quasarank" + ".cn")
    + "|" + r"\b" + "are" + "na" + r"\b",
    re.IGNORECASE,
)
_SITE = "https://" + "quasarank" + ".com"
_URL_END = r"(?=$|[\s)\]>\"'`]|[.,;:](?:$|[\s)\]>\"'`]))"
# Exact allowlisted public URL constants, each allowed only in the listed file (no unallowlisted subpaths, queries or subdomains).
PUBLIC_URLS = {
    "README.md": (
        _SITE + "/",
        _SITE + "/docs",
        _SITE + "/docs/mcp-and-agents",
        _SITE + "/docs/site-audit-rules",
        _SITE + "/audit",
    ),
    "internal/transport/cli/links.go": (
        _SITE + "/docs",
        _SITE + "/free-visibility-report?utm_source=oss&utm_medium=cli",
    ),
    "scripts/release-notes.py": (_SITE + "/docs",),
}
_PUBLIC_URL_RES = {
    rel: re.compile("|".join(re.escape(u) + _URL_END for u in urls))
    for rel, urls in PUBLIC_URLS.items()
}


def _strip_public_urls(rel, line):
    pattern = _PUBLIC_URL_RES.get(rel)
    return pattern.sub("", line) if pattern else line


HOST_PATH = re.compile(
    re.escape("/op" + "t/01-prod/")
    + "|" + _B + "/ho" + "me/[a-z_][a-z0-9_-]*/"
    + "|" + _B + "/Us" + "ers/[A-Za-z][A-Za-z0-9._-]*/"
)
SECRET = re.compile(
    r"\bs" + "k-[A-Za-z0-9_-]{6,}"
    + "|AI" + "za[0-9A-Za-z_-]{6,}"
    + "|gh" + "p_[0-9A-Za-z]{6,}"
    + "|AK" + "IA[0-9A-Z]{12,}"
    + "|-----BEG" + "IN [A-Z ]*PRIVATE" + " KEY-----"
)
URL = re.compile("https?" + "://")
EMOJI = re.compile("[\U0001F300-\U0001FAFF\\u2600-\\u27BF]")
BRAND = _alt(
    "open" + "quasar",
    "Open" + "Quasar",
)
UPSTREAM_NAME = re.compile("open" + r"(?:[-_]+|\s+)?" + "seo", re.IGNORECASE)
B2C = _alt(
    "shop" + "ify",
    "shop" + "ify_password",
    "store" + "front",
    "ai_overview" + "_shopping",
    "RestoreProduct" + "Cards",
    "local_rank" + "_trackers",
    "local" + "_seo",
    "local" + "-seo",
    "get_google_analytics" + "_ecommerce_performance",
    "external.google" + "_maps.api_key",
    "LAB_GOOGLE" + "_MAPS_API_KEY",
    flags=re.IGNORECASE,
)

USES = re.compile(r"^\s*(?:-\s*)?uses:\s*(\S+)(.*)$")
PIN_DOCKER = re.compile(r"^docker://\S+@sha256:[0-9a-f]{64}$")
PIN_REMOTE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:/\S+)?@[0-9a-f]{40}$")
PIN_COMMENT = re.compile(r"^\s+#\s*v\d")

SKIP_DIR_NAMES = {
    ".git",
    ".superpowers",
    ".claude",
    ".run",
    ".worktrees",
    ".idea",
    ".vscode",
    "__pycache__",
}
SKIP_PREFIXES = ("web/node_modules", "bin", "tmp", "internal/ui/dist")
SKIP_FILES = {".env.local", "web/package-lock.json"}
EMOJI_EXEMPT = ("internal/ui/widget/", "internal/ui/report-widgets/")
NOTICE_EXEMPT = {"NOTICE", "plugins/NOTICE"}


def _under(rel, prefix):
    return rel == prefix or rel.startswith(prefix + "/")


def _skip_dir(rel, name):
    if name in SKIP_DIR_NAMES:
        return True
    return any(_under(rel, p) for p in SKIP_PREFIXES)


def _skip_file(rel, name):
    if rel in SKIP_FILES or name == ".env.local":
        return True
    return name.startswith(".env.") and name != ".env.example"


def _is_test_file(rel):
    name = rel.rsplit("/", 1)[-1]
    return (
        name.endswith("_test.go")
        or name.endswith(".test.ts")
        or name.endswith(".test.tsx")
        or rel.startswith("scripts/tests/")
    )


def _check_uses(value, rest):
    value = value.strip("\"'")
    if value.startswith("./"):
        return None
    if value.startswith("docker://"):
        if PIN_DOCKER.match(value):
            return None
        return "docker image is not pinned by sha256 digest"
    if PIN_REMOTE.match(value):
        if PIN_COMMENT.match(rest):
            return None
        return "pinned action needs a trailing '# v<version>' comment"
    return "action is not pinned to a 40-hex commit SHA"


def _rel(root, path):
    try:
        rel = Path(path).relative_to(root).as_posix()
    except ValueError:
        rel = str(path)
    return "." if rel in ("", ".") else rel


def scan(root: Path) -> list[str]:
    root = Path(root)
    if not root.is_dir():
        return [f"{root}:0: [root] scan root does not exist or is not a directory"]
    out = []
    if not (root / "internal" / "provider").is_dir():
        out.append("internal/provider:0: [provider-literal] internal/provider directory is missing")

    def walk_error(err):
        where = _rel(root, err.filename) if err.filename else "."
        out.append(f"{where}:0: [unreadable] cannot list directory ({err.strerror or err})")

    for dirpath, dirnames, filenames in os.walk(root, onerror=walk_error):
        reldir = Path(dirpath).relative_to(root).as_posix()
        reldir = "" if reldir == "." else reldir
        dirnames[:] = sorted(
            d for d in dirnames if not _skip_dir((reldir + "/" + d).lstrip("/"), d)
        )
        for name in sorted(filenames):
            rel = (reldir + "/" + name).lstrip("/")
            if _skip_file(rel, name):
                continue
            if name.lower() == "readme.md" and rel != "README.md":
                out.append(f"{rel}:0: [readme] README.md is only allowed at the repository root")
            try:
                if not stat.S_ISREG(os.stat(root / rel).st_mode):
                    out.append(f"{rel}:0: [unreadable] not a regular file")
                    continue
                data = (root / rel).read_bytes()
            except OSError as err:
                out.append(f"{rel}:0: [unreadable] cannot read file ({err.strerror or err})")
                continue
            if b"\x00" in data:
                continue
            text = data.decode("utf-8", errors="replace")
            test_file = _is_test_file(rel)
            provider = (
                rel.startswith("internal/provider/")
                and rel.endswith(".go")
                and not rel.endswith("_test.go")
            )
            pin = rel.startswith(".github/workflows/") and rel.endswith((".yml", ".yaml"))
            emoji = not rel.startswith(EMOJI_EXEMPT)
            for lineno, line in enumerate(text.split("\n"), 1):
                hits = []
                line_for_internal = _strip_public_urls(rel, line)
                if INTERNAL_REF.search(line_for_internal) or INTERNAL_REF_CI.search(line_for_internal):
                    hits.append(("internal-ref", "internal identifier"))
                if HOST_PATH.search(line):
                    hits.append(("host-path", "absolute host path"))
                if SECRET.search(line):
                    hits.append(("secret-literal", "secret-shaped literal"))
                if provider and URL.search(line):
                    hits.append(("provider-literal", "hardcoded URL in provider code"))
                if emoji and EMOJI.search(line):
                    hits.append(("emoji", "emoji code point"))
                if not test_file and BRAND.search(line):
                    hits.append(("brand", "legacy brand identifier"))
                if rel not in NOTICE_EXEMPT and UPSTREAM_NAME.search(line):
                    hits.append(("brand", "forbidden upstream identifier"))
                if not test_file and name != "NOTICE" and B2C.search(line):
                    hits.append(("b2c", "e-commerce or B2C identifier"))
                if pin:
                    m = USES.match(line)
                    if m:
                        problem = _check_uses(m.group(1), m.group(2))
                        if problem:
                            hits.append(("action-pin", problem))
                for rule, msg in hits:
                    out.append(f"{rel}:{lineno}: [{rule}] {msg}")
    return sorted(out)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="Quasarank clean-room scan")
    parser.add_argument("--root", default=str(Path(__file__).resolve().parent.parent))
    args = parser.parse_args(argv)
    violations = scan(Path(args.root))
    if not violations:
        print("clean-room-check: PASS")
        return 0
    for v in violations:
        print(v)
    print(f"clean-room-check: FAIL ({len(violations)} violations)")
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
