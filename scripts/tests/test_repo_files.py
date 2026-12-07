import json
import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

from _load import load_script

REPO = Path(__file__).resolve().parents[2]

GITIGNORE_ENTRIES = [
    ".env",
    ".env.local",
    ".env.*",
    "!.env.example",
    "bin/",
    "tmp/",
    "/node_modules/",
    "web/node_modules/",
    "internal/ui/dist/assets/",
    "*.pem",
    "*.key",
    "*.pat",
    "*.token",
    "AGENTS.md",
    "CLAUDE.md",
    ".DS_Store",
    "__pycache__/",
    ".claude/",
    ".superpowers/",
    ".run/",
    ".worktrees/",
    ".idea/",
    ".vscode/",
    "*.db",
    "*.db-wal",
    "*.db-shm",
]

MIT_LICENSE = """MIT License

Copyright (c) 2026 Quasarank Contributors

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
"""

MANIFESTS = [
    "plugins/.claude-plugin/plugin.json",
    "plugins/.codex-plugin/plugin.json",
    "plugins/.cursor-plugin/plugin.json",
]

NEUTRAL_SURFACES = (
    "web/index.html",
    "scripts/ui-placeholders.sh",
    "internal",
    "plugins",
    "web/src",
    "README.md",
    ".github",
)

INDUSTRY_LOCK = re.compile(r"\b(?:b2b|saas)\b", re.I)

_NEUTRAL_SKIP_DIRS = frozenset({"testdata", "__tests__", "test", "testutil"})
_NEUTRAL_SKIP_SUFFIXES = ("_test.go", ".test.ts", ".test.tsx")


def _neutral_surface_files():
    crc = load_script("clean-room-check")
    skip_dirs = set(crc.SKIP_DIR_NAMES) | _NEUTRAL_SKIP_DIRS
    out = []
    for entry in NEUTRAL_SURFACES:
        path = REPO / entry
        if path.is_file():
            out.append(entry)
            continue
        if not path.is_dir():
            raise FileNotFoundError(entry)
        for root, dirs, files in os.walk(path):
            base = Path(root).relative_to(REPO).as_posix()
            dirs[:] = sorted(d for d in dirs if d not in skip_dirs and base + "/" + d != "internal/ui")
            for name in sorted(files):
                rel = base + "/" + name
                if name.endswith(_NEUTRAL_SKIP_SUFFIXES):
                    continue
                if b"\x00" in (REPO / rel).read_bytes():
                    continue
                out.append(rel)
    return out


class RepoFilesTest(unittest.TestCase):
    def test_gitignore_covers_local_artifacts(self):
        lines = (REPO / ".gitignore").read_text().splitlines()
        entries = [x for x in lines if x.strip() and not x.startswith("#")]
        self.assertEqual(entries, GITIGNORE_ENTRIES)

    def test_gitignore_covers_every_scanner_skip_dir(self):
        crc = load_script("clean-room-check")
        lines = (REPO / ".gitignore").read_text().splitlines()
        ignored = {x.strip().rstrip("/") for x in lines if x.strip() and not x.startswith("#")}
        for name in sorted(crc.SKIP_DIR_NAMES - {".git"}):
            self.assertIn(name, ignored, name)

    def test_root_node_modules_ignored(self):
        lines = (REPO / ".gitignore").read_text().splitlines()
        self.assertIn("/node_modules/", lines)

    def test_license_is_canonical_mit(self):
        self.assertEqual((REPO / "LICENSE").read_text(), MIT_LICENSE)
        self.assertEqual(MIT_LICENSE.splitlines()[2], "Copyright (c) 2026 Quasarank Contributors")

    def test_manifests_declare_mit(self):
        pkg = json.loads((REPO / "web/package.json").read_text())
        self.assertEqual(pkg.get("license"), "MIT")
        for rel in MANIFESTS:
            data = json.loads((REPO / rel).read_text())
            self.assertEqual(data.get("license"), "MIT", rel)
            self.assertEqual(data.get("version"), "1.0.0", rel)

    def test_ui_placeholder_script_writes_expected_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = dict(os.environ, UI_DIR=tmp)
            subprocess.run(["bash", str(REPO / "scripts/ui-placeholders.sh")], check=True, env=env)
            index = Path(tmp, "dist/index.html").read_text()
            self.assertIn('<div id="root"></div>', index)
            self.assertNotIn("<script", index)
            title = re.compile(r"<title>([^<]*)</title>")
            generated = title.search(index).group(1)
            self.assertEqual(generated, "Quasarank Lite — Open-Source SEO &amp; GEO Workbench")
            self.assertEqual(generated, title.search((REPO / "web/index.html").read_text()).group(1))
            self.assertIn('<div id="widget-root"></div>', Path(tmp, "widget/index.html").read_text())
            self.assertIn('<script type="module"></script>', Path(tmp, "widget/index.html").read_text())
            self.assertIn("LabReportWidgets", Path(tmp, "report-widgets/v1.js").read_text())

    def test_product_surfaces_are_industry_neutral(self):
        hits = []
        for rel in _neutral_surface_files():
            text = (REPO / rel).read_text(encoding="utf-8", errors="replace")
            for lineno, line in enumerate(text.splitlines(), 1):
                if INDUSTRY_LOCK.search(line):
                    hits.append(f"{rel}:{lineno}: {line.strip()}")
        self.assertEqual(hits, [], "\n".join(hits))

    def _public_docs(self):
        docs = [REPO / n for n in ("README.md", "SECURITY.md", "CHANGELOG.md")]
        docs += sorted((REPO / ".github").glob("**/*.md"))
        return docs

    def test_public_docs_present(self):
        for name in ("README.md", "SECURITY.md", "CHANGELOG.md"):
            self.assertTrue((REPO / name).is_file(), name)
        readme = (REPO / "README.md").read_text()
        for target in ("SECURITY.md", "LICENSE", "NOTICE", "plugins/NOTICE"):
            self.assertIn("](" + target + ")", readme, target)
        notes = load_script("release-notes")
        self.assertTrue(notes.extract((REPO / "CHANGELOG.md").read_text(), "0.1.0"))

    def test_markdown_relative_links_resolve(self):
        link = re.compile(r"\]\(([^)\s]+)\)")
        for doc in self._public_docs():
            for target in link.findall(doc.read_text()):
                if re.match(r"^([a-zA-Z][a-zA-Z0-9+.-]*:|#)", target):
                    continue
                path = target.split("#", 1)[0]
                self.assertTrue((doc.parent / path).exists(), f"{doc.name}: {target}")

    def test_public_docs_make_no_telemetry_pledge(self):
        for doc in self._public_docs():
            self.assertNotIn("telemetry", doc.read_text().lower(), doc.name)

    def test_governance_files_present(self):
        gh = REPO / ".github"
        owners = (gh / "CODEOWNERS").read_text().splitlines()
        for path in ("/.github/", "/LICENSE", "/NOTICE", "/SECURITY.md", "/plugins/",
                     "/internal/infra/netguard/", "/internal/archtest/",
                     "/scripts/", "/Makefile", "/.gitleaks.toml"):
            self.assertIn(f"{path} @quasarank/maintainers", [" ".join(l.split()) for l in owners], path)
        self.assertIn("blank_issues_enabled: false", (gh / "ISSUE_TEMPLATE/config.yml").read_text())
        self.assertIn("security/advisories/new", (gh / "ISSUE_TEMPLATE/config.yml").read_text())
        for name in ("bug.yml", "feature.yml"):
            form = (gh / "ISSUE_TEMPLATE" / name).read_text()
            for label in ("TL;DR", "What is happening?", "What should happen?", "Extra context"):
                self.assertIn(label, form, name)
        dep = (gh / "dependabot.yml").read_text()
        self.assertIn("version: 2", dep)
        for eco, d in (("gomod", "/"), ("npm", "/web"), ("github-actions", "/")):
            self.assertRegex(dep, rf"package-ecosystem: {eco}\n\s+directory: {d}\n")
        self.assertEqual(dep.count("default-days: 8"), 3)
        self.assertEqual(dep.count("interval: weekly"), 3)
        pr = (gh / "PULL_REQUEST_TEMPLATE.md").read_text()
        self.assertIn("make clean-room-check", pr)
        self.assertIn("(https://github.com/quasarank/quasarank/blob/main/LICENSE)", pr)
        self.assertNotIn("](../LICENSE)", pr)
        self.assertIn("make clean-room-check", (gh / "CONTRIBUTING.md").read_text())
        self.assertIn("](.github/CONTRIBUTING.md)", (REPO / "README.md").read_text())

    def test_workflows_present_and_wired(self):
        wf = REPO / ".github" / "workflows"
        ci = (wf / "ci.yml").read_text()
        rel = (wf / "release.yml").read_text()
        for job in ("placeholder-go-test:", "full-verify:", "secret-scan:"):
            self.assertIn(job, ci)
        self.assertIn("make clean-room-check", ci)
        self.assertIn("unittest discover", ci)
        test_dsn_re = re.compile(
            r"QUASARANK_TEST_DATABASE_URL:\s*postgres://[^\s]+/[A-Za-z0-9_]+_test(?:\?|$)",
            re.M,
        )
        for job in ("placeholder-go-test", "full-verify"):
            self.assertRegex(self._job(ci, job), test_dsn_re)
        full = self._job(ci, "full-verify")
        self.assertIn("gofmt -l .", full)
        self.assertLess(full.index("gofmt -l ."), full.index("go vet ./..."))
        self.assertNotIn("LAB_TEST_DATABASE_URL", ci)
        self.assertIn("scripts/release-notes.py", rel)
        self.assertLess(rel.index("scripts/release-notes.py"), rel.index("go build"))
        for suffix in ("linux_amd64.tar.gz", "linux_arm64.tar.gz", "darwin_amd64.tar.gz",
                       "darwin_arm64.tar.gz", "windows_amd64.zip"):
            self.assertIn(suffix, rel)
        self.assertIn("SHA256SUMS.txt", rel)

    @staticmethod
    def _job(text, name):
        start = text.index(f"  {name}:\n")
        nxt = re.search(r"^  [A-Za-z0-9_-]+:\n", text[start + 1:], re.M)
        return text[start:start + 1 + nxt.start()] if nxt else text[start:]

    def test_license_gate_warms_the_module_cache(self):
        make = (REPO / "Makefile").read_text()
        recipe = re.search(r"^license-check:\n((?:\t.*\n)+)", make, re.M).group(1).splitlines()
        self.assertEqual([l.strip() for l in recipe],
                         ["go mod download", "python3 ./scripts/license-check.py"])
        wf = REPO / ".github" / "workflows"
        full = self._job((wf / "ci.yml").read_text(), "full-verify")
        rel = (wf / "release.yml").read_text()
        for text in (full, rel):
            self.assertIn("go mod download", text)
            self.assertLess(text.index("go mod download"), text.index("make clean-room-check"))
        self.assertIn("go mod download", (REPO / ".github/CONTRIBUTING.md").read_text())

    def test_workflow_hardening(self):
        wf = REPO / ".github" / "workflows"
        place = self._job((wf / "ci.yml").read_text(), "placeholder-go-test")
        guard = "./scripts/ui-placeholders.sh && git diff --exit-code -- internal/ui"
        self.assertIn(guard, place)
        self.assertLess(place.index(guard), place.index("go test -race ./..."))
        rel = (wf / "release.yml").read_text()
        self.assertIn("npm --prefix ./web ci --ignore-scripts", rel)
        self.assertIn("${RUNNER_TEMP}/release-notes.md", rel)
        self.assertNotIn("> notes.md", rel)
        self.assertNotIn("--notes-file notes.md", rel)

    def test_readme_is_minimal_quickstart(self):
        readme = (REPO / "README.md").read_text()
        site = "https://" + "quasarank" + ".com"
        docs = site + "/docs"
        docs_mcp = docs + "/mcp-and-agents"
        docs_audit_rules = docs + "/site-audit-rules"
        audit = site + "/audit"
        lines = readme.splitlines()
        self.assertLessEqual(len(lines), 80)
        self.assertEqual(lines[0], "# Quasarank Lite")
        self.assertIn(
            f"Quasarank Cloud (managed platform): [{site}/]({site}/) · "
            f"Documentation & Deployment Guide: [{docs}]({docs})",
            readme,
        )
        self.assertIn("## Quasarank Lite and Quasarank Cloud", readme)
        self.assertIn(f"**Quasarank Cloud ([{site}/]({site}/)):**", readme)
        self.assertIn(f"Compare editions at [{docs}]({docs}).", readme)
        self.assertIn("For binary checksum verification, Docker/source builds, full `.env` reference, CLI flags, "
                      f"and troubleshooting, read the official documentation: [{docs}]({docs})", readme)
        self.assertIn("For HTTP Bearer token auth, Claude Code / Cursor / Codex plugins, 30+ audit rules, "
                      f"and provider slots, see [{docs}]({docs}).", readme)
        self.assertEqual(
            set(re.findall(re.escape(site) + r"[^\s)\]>\"'`]*", readme)),
            {site + "/", docs, docs_mcp, docs_audit_rules, audit},
        )
        self.assertEqual(readme.count(f"]({site}/)"), 2)
        self.assertEqual(readme.count(f"]({docs})"), 4)
        self.assertEqual(readme.count(f"]({docs_mcp})"), 1)
        self.assertEqual(readme.count(f"]({docs_audit_rules})"), 1)
        self.assertEqual(readme.count(f"]({audit})"), 1)
        self.assertIn(f"[MCP server setup for Claude Code & Cursor]({docs_mcp})", readme)
        self.assertIn(f"[Site audit rules reference (46 hosted / 33 Lite)]({docs_audit_rules})", readme)
        self.assertIn(f"[Free 10-page 46-rule SEO & GEO audit + AI visibility check]({audit})", readme)
        self.assertNotIn("free-visibility-report", readme)
        self.assertNotIn("utm_", readme)
        self.assertIn("(`~/.config/quasarank/.env` on Linux)", readme)
        self.assertEqual(re.findall(r"^(\d)\. ", readme, re.M), ["1", "2"])
        order = ["quasarank web", "quasarank config init", "QUASARANK_DATABASE_URL=postgres://", '"args": ["mcp", "--stdio"]']
        self.assertEqual([readme.index(s) for s in order], sorted(readme.index(s) for s in order))
        blocks = re.findall(r"```json\n(.*?)\n```", readme, re.S)
        self.assertEqual(len(blocks), 1)
        self.assertEqual(len(blocks[0].splitlines()), 7)
        self.assertEqual(json.loads(blocks[0]), json.loads((REPO / "plugins/.mcp.json").read_text()))
        for needle in ("SQLite", "PostgreSQL 16", "127.0.0.1:7810"):
            self.assertIn(needle, readme, needle)
        for moved in ("docker run", "SHA256SUMS", "sha256sum", "make db-init", "make build", "mcp token generate",
                      "QUASARANK_BUDGET_", ".mcp.http.json", "Roadmap"):
            self.assertNotIn(moved, readme, moved)
        for banned in ("open" + "quasar", "pro cloud"):
            self.assertNotIn(banned, readme.lower(), banned)
        self.assertFalse((REPO / "docs").exists(), "no in-repo docs tree")

    def test_contributing_lists_gate_prerequisites(self):
        text = (REPO / ".github/CONTRIBUTING.md").read_text()
        for needle in ("npm --prefix ./web ci", "docker compose up -d && make db-init",
                       "QUASARANK_DB_PROVIDER=postgres", "QUASARANK_TEST_DATABASE_URL",
                       "SQLite", "schema_parity_test.go",
                       "scripts/env-align-check.py", "_test", "make restore-ui-placeholders"):
            self.assertIn(needle, text, needle)
        self.assertNotIn("LAB_TEST_DATABASE_URL", text)

    def test_lint_runs_env_align_check_and_gofmt_before_go_vet(self):
        make = (REPO / "Makefile").read_text()
        recipe = re.search(r"^lint:\n((?:\t.*\n)+)", make, re.M).group(1).splitlines()
        self.assertEqual(recipe[0].strip(), "python3 ./scripts/env-align-check.py")
        self.assertIn("gofmt -l .", recipe[1])
        self.assertEqual(recipe[2].strip(), "go vet ./...")
        self.assertNotIn("LAB_", make)

    def test_positioning_is_open_source_workbench_everywhere(self):
        pins = {
            "README.md": (
                "Local-first, single-binary SEO and GEO workbench (MIT open-source edition) — built to help your site "
                "rank everywhere search happens. Built with Go, CLI, MCP server, embedded React UI, and SQLite (default) "
                "or PostgreSQL 16.",
                "It is built for technical SEO specialists, developers, and growth teams, in-house or at agencies that "
                "manage several client sites, on websites in any industry.",
            ),
            ".github/CONTRIBUTING.md": ("a local-first SEO and generative engine optimization (GEO) workbench.",
                                        "online retail e-commerce integrations", "consumer brick-and-mortar local listings"),
            ".github/PULL_REQUEST_TEMPLATE.md": ("- [ ] The change stays within SEO and GEO workbench scope.",),
            ".github/ISSUE_TEMPLATE/feature.yml": ("why it matters for your SEO and GEO work.",),
            "CHANGELOG.md": ("- Repositioned the open-source edition as `Quasarank Lite — Open-Source SEO & GEO Workbench`",
                             "- Project and context workspace for B2B SaaS SEO and GEO work."),  # 0.1.0 history stays verbatim
        }
        if (REPO / "AGENTS.md").is_file():
            pins["AGENTS.md"] = ("Generative Engine Optimization (GEO) workbench: a Go 1.26.5 backend",)
            self.assertIsNone(INDUSTRY_LOCK.search((REPO / "AGENTS.md").read_text()), "AGENTS.md")
        for rel, needles in pins.items():
            text = (REPO / rel).read_text()
            for needle in needles:
                self.assertIn(needle, text, rel)
        crc = load_script("clean-room-check")
        stale = re.compile(r"b2b\W+" + "agentic", re.I)
        for root, dirs, files in os.walk(REPO):
            base = Path(root).relative_to(REPO).as_posix()
            base = "" if base == "." else base + "/"
            dirs[:] = [d for d in dirs if d not in crc.SKIP_DIR_NAMES and not any(
                base + d == s or (base + d).startswith(s + "/") for s in crc.SKIP_PREFIXES)]
            for name in files:
                if name.startswith(".env") and name != ".env.example":
                    continue
                rel = base + name
                data = (REPO / rel).read_bytes()
                if b"\x00" in data:
                    continue
                self.assertIsNone(stale.search(data.decode("utf-8", errors="replace")), rel)


if __name__ == "__main__":
    unittest.main()
