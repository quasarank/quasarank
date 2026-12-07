import contextlib
import io
import os
import tempfile
import unittest
from unittest import mock
from pathlib import Path

from _load import SCRIPTS_DIR, load_script

crc = load_script("clean-room-check")

SHA40 = "a" * 40
SHA64 = "b" * 64
SITE = "https://" + "quasarank" + ".com"
DOCS = SITE + "/docs"
DOCS_MCP = DOCS + "/mcp-and-agents"
DOCS_AUDIT_RULES = DOCS + "/site-audit-rules"
AUDIT = SITE + "/audit"
REPORT = SITE + "/free-visibility-report?utm_source=oss&utm_medium=cli"


def write(root: Path, rel: str, text: str) -> None:
    path = root / rel
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def new_root(tmp) -> Path:
    """A fixture root that already has the internal/provider directory the scan requires."""
    root = Path(tmp)
    (root / "internal/provider").mkdir(parents=True, exist_ok=True)
    return root


def rules_of(violations):
    out = []
    for v in violations:
        path, _line, rest = v.split(":", 2)
        out.append((path, rest.split("]")[0].strip(" [")))
    return sorted(out)


class ScanTest(unittest.TestCase):
    def test_each_rule_fires_once(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "a/internal_ref.txt", "see " + "lab-" + "are" + "na here\n")
            write(root, "a/host_path.txt", "cd /home/" + "alice/x\n")
            write(root, "a/secret.txt", "key = " + "s" + "k-abcdefgh\n")
            write(root, "internal/provider/c.go", 'var u = "https' + '://x"\n')
            write(root, "plugins/README.md", "docs\n")
            write(root, "a/emoji.txt", "hi " + chr(0x1F680) + "\n")
            write(root, "a/brand.txt", "name " + "Open" + "Quasar" + "\n")
            write(root, "a/b2c.txt", "uses " + "Shop" + "ify" + "\n")
            write(root, ".github/workflows/ci.yml", "steps:\n  - uses: actions/setup-go@v5\n")
            got = rules_of(crc.scan(root))
            want = sorted([
                ("a/internal_ref.txt", "internal-ref"),
                ("a/host_path.txt", "host-path"),
                ("a/secret.txt", "secret-literal"),
                ("internal/provider/c.go", "provider-literal"),
                ("plugins/README.md", "readme"),
                ("a/emoji.txt", "emoji"),
                ("a/brand.txt", "brand"),
                ("a/b2c.txt", "b2c"),
                (".github/workflows/ci.yml", "action-pin"),
            ])
            self.assertEqual(got, want)

    def test_violation_format(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, "d/x.txt", "ok\nbad " + "71" + "-qsr\n")
            write(root, "sub/readme.MD", "x\n")
            got = crc.scan(root)
            self.assertEqual(len(got), 2)
            self.assertTrue(got[0].startswith("d/x.txt:2: [internal-ref] "), got)
            self.assertTrue(got[1].startswith("sub/readme.MD:0: [readme] "), got)

    def test_near_misses_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "README.md", "root readme\n")
            write(root, "a/near.txt", "\n".join([
                "disk-cache",
                "risk-free",
                '"https://example.com/home/about/"',
                '"/home/"',
                '"s' + 'k-" + "x"',
            ]) + "\n")
            write(root, "internal/provider/c_test.go", 'var u = "https' + '://x"\n')
            write(root, "internal/ui/widget/index.html", "x " + chr(0x1F680) + "\n")
            write(root, "internal/ui/report-widgets/v1.js", "x " + chr(0x2705) + "\n")
            write(root, ".env.local", "k=" + "s" + "k-abcdefgh\n")
            write(root, ".env.prod", "k=" + "s" + "k-abcdefgh\n")
            write(root, "web/node_modules/x.js", "k=" + "s" + "k-abcdefgh\n")
            write(root, "web/node_modules/README.md", "x\n")
            write(root, ".superpowers/n.txt", "lab-" + "are" + "na\n")
            write(root, "web/package-lock.json", "lab-" + "are" + "na\n")
            write(root, "scripts/__pycache__/x.pyc", "lab-" + "are" + "na\n")
            (root / "bin").mkdir()
            (root / "bin" / "b.txt").write_text("lab-" + "are" + "na\n", encoding="utf-8")
            (root / "internal/ui/dist").mkdir(parents=True)
            (root / "internal/ui/dist/i.html").write_text("lab-" + "are" + "na\n", encoding="utf-8")
            (root / "blob.bin").write_bytes(b"\x00lab-" + b"are" + b"na")
            write(root, "internal/domain/audit_test.go", "x " + "Open" + "Quasar" + "\n")
            write(root, "web/src/a.test.tsx", "x " + "Shop" + "ify" + "\n")
            write(root, "scripts/tests/t.py", "x " + "Shop" + "ify" + "\n")
            write(root, "NOTICE", "x " + "Shop" + "ify" + "\n")
            write(root, ".env.example", "A=1\n")
            write(root, ".github/workflows/ci.yml", "\n".join([
                "jobs:",
                "  a:",
                "    steps:",
                f"      - uses: actions/checkout@{SHA40} # v5.0.0",
                "      - uses: ./local",
                f"      - uses: docker://img@sha256:{SHA64}",
            ]) + "\n")
            self.assertEqual(crc.scan(root), [])

    def test_dotfiles_at_root_are_scanned(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, ".air.toml", "p = /home/" + "alice/x\n")
            write(root, ".env.example", "p = " + "71" + "-qsr\n")
            self.assertEqual(
                rules_of(crc.scan(root)),
                [(".air.toml", "host-path"), (".env.example", "internal-ref")],
            )

    def test_action_pin_variants(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, ".github/workflows/a.yaml", "\n".join([
                f"- uses: actions/checkout@{SHA40}",
                f"- uses: actions/checkout@{SHA40} # main",
                "- uses: docker://img:latest",
                f"- uses: org/repo/sub@{SHA40} # v1",
            ]) + "\n")
            got = crc.scan(root)
            self.assertEqual(len(got), 3, got)
            self.assertIn(":1: [action-pin]", got[0])

    def test_plugin_dot_directories_are_scanned(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, "plugins/.claude-plugin/README.md", "x\n")
            write(root, "plugins/.claude-plugin/plugin.json", "k = " + "s" + "k-abcdefgh\n")
            self.assertEqual(
                rules_of(crc.scan(root)),
                [
                    ("plugins/.claude-plugin/README.md", "readme"),
                    ("plugins/.claude-plugin/plugin.json", "secret-literal"),
                ],
            )

    def test_named_tool_directories_are_skipped(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            for d in (".git", ".superpowers", ".claude", ".run", ".worktrees",
                      ".idea", ".vscode", "__pycache__", "sub/.git"):
                write(root, d + "/x.md", "lab-" + "are" + "na " + "s" + "k-abcdefgh\n")
            self.assertEqual(crc.scan(root), [])

    def test_scripts_pass_their_own_scan(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            for src in list(SCRIPTS_DIR.glob("*.py")) + list((SCRIPTS_DIR / "tests").glob("*.py")):
                rel = src.relative_to(SCRIPTS_DIR.parent)
                write(root, rel.as_posix(), src.read_text(encoding="utf-8"))
            self.assertTrue((root / "scripts/clean-room-check.py").exists())
            self.assertEqual(crc.scan(root), [])

    def test_main_exit_codes(self):
        with tempfile.TemporaryDirectory() as tmp:
            clean = new_root(Path(tmp) / "clean")
            dirty = new_root(Path(tmp) / "dirty")
            write(clean, "ok.txt", "fine\n")
            write(dirty, "bad.txt", "x " + "71" + "-qsr\n")
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                self.assertEqual(crc.main(["--root", str(clean)]), 0)
            self.assertIn("clean-room-check: PASS", out.getvalue())
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                self.assertEqual(crc.main(["--root", str(dirty)]), 1)
            lines = out.getvalue().strip().splitlines()
            self.assertTrue(lines[-1].startswith("clean-room-check: FAIL ("), lines)
            self.assertIn("bad.txt:1: [internal-ref]", lines[0])


    def test_cloud_domains_and_whole_word_internal_name(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            word = "are" + "na"
            write(root, "a/com.txt", "see app." + "quasarank" + ".COM/x\n")
            write(root, "a/cn.txt", "see " + "Quasarank" + ".cn\n")
            write(root, "a/word.txt", "the Lab " + word.capitalize() + " harness\n")
            write(root, "a/upper.txt", "x = " + word.upper() + "\n")
            write(root, "a/near.txt", "\n".join([
                word + "s",
                "sub" + word,
                word + "_x",
                "quasarank" + "-cn",
            ]) + "\n")
            self.assertEqual(
                rules_of(crc.scan(root)),
                [
                    ("a/cn.txt", "internal-ref"),
                    ("a/com.txt", "internal-ref"),
                    ("a/upper.txt", "internal-ref"),
                    ("a/word.txt", "internal-ref"),
                ],
            )

    def test_public_urls_are_allowed_only_in_their_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, "README.md", f"Website: [{SITE}/]({SITE}/) · Docs: [{DOCS}]({DOCS}). See {DOCS}\n"
                                     f"Read {DOCS}. Then {DOCS}, or {DOCS}: ok\n"
                                     f"| MCP | [Setup]({DOCS_MCP}) |\n"
                                     f"| Rules | [Rules]({DOCS_AUDIT_RULES}) |\n"
                                     f"| Audit | [Audit]({AUDIT}) |\n")
            write(root, "internal/transport/cli/links.go", f'const a = "{DOCS}"\nconst b = "{REPORT}"\n')
            write(root, "scripts/release-notes.py", f'H = "Guide: {DOCS}"\n')
            self.assertEqual(crc.scan(root), [])
            self.assertEqual(crc.PUBLIC_URLS, {
                "README.md": (SITE + "/", DOCS, DOCS_MCP, DOCS_AUDIT_RULES, AUDIT),
                "internal/transport/cli/links.go": (DOCS, REPORT),
                "scripts/release-notes.py": (DOCS,),
            })
            write(root, "CHANGELOG.md", f"see {DOCS}\nsee {DOCS_MCP}\nsee {DOCS_AUDIT_RULES}\nsee {AUDIT}\n")
            write(root, "internal/transport/cli/root.go", f'u := "{DOCS}"\n')
            write(root, "internal/transport/cli/links_test.go", f'u := "{DOCS}"\n')
            write(root, "README.md", f"{REPORT}\n")
            write(root, "scripts/release-notes.py", f'H = "{SITE}/"\nM = "{DOCS_MCP}"\nR = "{DOCS_AUDIT_RULES}"\nA = "{AUDIT}"\n')
            self.assertEqual(rules_of(crc.scan(root)), sorted(
                [(f, "internal-ref") for f in (
                    "CHANGELOG.md", "CHANGELOG.md", "CHANGELOG.md", "CHANGELOG.md",
                    "README.md", "internal/transport/cli/links_test.go",
                    "internal/transport/cli/root.go",
                    "scripts/release-notes.py", "scripts/release-notes.py",
                    "scripts/release-notes.py", "scripts/release-notes.py")]
            ))

    def test_public_url_near_misses_are_violations(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            near = [DOCS + "/", DOCS + "/install", DOCS + "?utm_source=github", DOCS + "#mcp", SITE + "/doc",
                    "https://docs." + "quasarank" + ".com/", "http://" + "quasarank" + ".com/docs", DOCS.upper(),
                    f"[{DOCS}]({DOCS}) and {SITE}/pricing", "https://" + "quasarank" + ".cn/",
                    DOCS + ".html", SITE + "/.well-known/x", DOCS + ":8080",
                    DOCS_MCP + "/", DOCS_MCP + "?utm_source=github", DOCS_AUDIT_RULES + "#top",
                    AUDIT + "/", AUDIT + "?utm_source=github", SITE + "/free-visibility-report"]
            write(root, "README.md", "\n".join(near) + "\n")
            write(root, "internal/transport/cli/links.go", f'const b = "{REPORT}&x=1"\nconst c = "{REPORT}.evil"\n')
            got = crc.scan(root)
            self.assertTrue(all("[internal-ref]" in v for v in got), got)
            self.assertEqual(sorted(v.split(": [")[0] for v in got),
                             sorted([f"README.md:{i}" for i in range(1, len(near) + 1)]
                                    + ["internal/transport/cli/links.go:1", "internal/transport/cli/links.go:2"]))

    def test_missing_provider_directory_is_a_violation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            write(root, "ok.txt", "fine\n")
            got = crc.scan(root)
            self.assertEqual(len(got), 1, got)
            self.assertTrue(got[0].startswith("internal/provider:0: [provider-literal] "), got)

    def test_nonexistent_or_file_root_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            missing = Path(tmp) / "missing"
            afile = Path(tmp) / "afile"
            afile.write_text("x\n", encoding="utf-8")
            for bad in (missing, afile):
                got = crc.scan(bad)
                self.assertEqual(len(got), 1, got)
                self.assertIn("[root]", got[0])
                out = io.StringIO()
                with contextlib.redirect_stdout(out):
                    self.assertEqual(crc.main(["--root", str(bad)]), 1)
                self.assertIn("clean-room-check: FAIL (1 violations)", out.getvalue())

    def test_walk_error_is_a_violation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, "ok.txt", "fine\n")
            real_walk = crc.os.walk

            def failing_walk(top, onerror=None, **kw):
                if onerror is not None:
                    onerror(PermissionError(13, "Permission denied", str(Path(top) / "locked")))
                yield from real_walk(top, onerror=onerror, **kw)

            with mock.patch.object(crc.os, "walk", failing_walk):
                got = crc.scan(root)
            self.assertEqual(len(got), 1, got)
            self.assertTrue(got[0].startswith("locked:0: [unreadable] "), got)

    @unittest.skipIf(os.geteuid() == 0, "root can read mode-000 paths")
    def test_unreadable_file_and_directory_are_violations(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = new_root(tmp)
            write(root, "secret.txt", "x\n")
            (root / "locked").mkdir()
            write(root, "locked/inner.txt", "x\n")
            os.chmod(root / "secret.txt", 0)
            os.chmod(root / "locked", 0)
            try:
                got = rules_of(crc.scan(root))
            finally:
                os.chmod(root / "locked", 0o755)
                os.chmod(root / "secret.txt", 0o644)
            self.assertEqual(got, [("locked", "unreadable"), ("secret.txt", "unreadable")])

    def test_upstream_identifier_variants_fail_even_in_tests_except_notice_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            bad = new_root(Path(tmp) / "bad")
            cases = [
                ("a/prod.go", "package p // " + "open" + "seo\n"),
                ("a/prod_test.go", "var x = " + '"' + "open" + "SeoWidget" + '"\n'),
                ("web/src/a.test.tsx", "// " + "Open" + "SEO\n"),
                ("scripts/tests/t.py", "# " + "open" + "-seo\n"),
                ("AGENTS.md", "See " + "open" + " seo\n"),
                ("testdata/c.json", '{"k": "' + "open" + '_seo"}\n'),
                ("a/multi.txt", "x " + "open" + "  seo\n"),
                ("internal/sub/NOTICE", "Portions from " + "OPEN" + "SEO\n"),
            ]
            for rel, content in cases:
                write(bad, rel, content)
            got = crc.scan(bad)
            self.assertEqual(
                rules_of(got),
                sorted((rel, "brand") for rel, _ in cases),
            )
            self.assertEqual(
                got,
                sorted(f"{rel}:1: [brand] forbidden upstream identifier" for rel, _ in cases),
            )

            ok = new_root(Path(tmp) / "ok")
            write(ok, "NOTICE", "Portions derived from " + "Open" + "SEO\n")
            write(ok, "plugins/NOTICE", "Portions derived from " + "open" + "-seo\n")
            write(ok, "a/prose.md", "open source SEO and open-source SEO\n")
            write(ok, "AGENTS.md", "Never write `open` + `-seo` or `open` + `seo`.\n")
            self.assertEqual(crc.scan(ok), [])

if __name__ == "__main__":
    unittest.main()
