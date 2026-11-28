import contextlib
import io
import os
import tempfile
import unittest
from pathlib import Path

from _load import load_script

REPO = Path(__file__).resolve().parents[2]
mod = load_script("env-align-check")

EXAMPLE = (
    "# Within each tier, QUASARANK_* takes precedence over legacy LAB_* aliases.\n"
    "QUASARANK_DATABASE_URL=\n"
    "# QUASARANK_TEST_DATABASE_URL=\n"
    "#   PageSpeed:  https://example.invalid/v5\n"
    "QUASARANK_OPENROUTER_API_KEY=\n"
)


class EnvAlignCheckTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.tmp = Path(self._tmp.name)
        self.example = self.tmp / ".env.example"
        self.example.write_text(EXAMPLE)
        self.local = self.tmp / ".env.local"

    def write_local(self, data, mode=0o600):
        if isinstance(data, str):
            data = data.encode("utf-8")
        self.local.write_bytes(data)
        os.chmod(self.local, mode)

    def run_main(self, local=None):
        out = io.StringIO()
        target = self.local if local is None else local
        with contextlib.redirect_stdout(out):
            rc = mod.main(["--example", str(self.example), "--env-file", str(target)])
        return rc, out.getvalue()

    def test_aligned_env_local_passes(self):
        self.write_local(
            "QUASARANK_DATABASE_URL=postgres://u:canary-pw-0451@h/x\n"
            "export QUASARANK_TEST_DATABASE_URL=v\n"
            "# QUASARANK_OPENROUTER_API_KEY=old\n"
            "# QUASARANK_DATABASE_URL=old\n"
            "\n"
            "# free-form note\n"
        )
        rc, out = self.run_main()
        self.assertEqual(rc, 0, out)
        self.assertTrue(out.startswith("env-align-check: PASS (.env.local aligned"), out)

    def test_undeclared_keys_are_named_without_values(self):
        self.write_local(
            "LAB_OPENROUTER_API_KEY=canary-or-0451\n"
            "DATABASE_URL=postgres://u:canary-pw-0451@h/x\n"
            "FOO_BAR=canary-foo-0451\n"
            "# LAB_TEST_DATABASE_URL=postgres://u:canary-pw-0452@h/x_test\n"
        )
        rc, out = self.run_main()
        self.assertEqual(rc, 1)
        for n, key in enumerate(
            ["LAB_OPENROUTER_API_KEY", "DATABASE_URL", "FOO_BAR", "LAB_TEST_DATABASE_URL"], 1
        ):
            self.assertIn(f"{self.local}:{n}: undeclared key {key}", out)
        self.assertIn("declare in .env.example first or migrate to canonical QUASARANK_* name", out)
        self.assertNotIn("canary-", out)

    def test_duplicate_active_key_fails(self):
        self.write_local("QUASARANK_DATABASE_URL=a\nQUASARANK_DATABASE_URL=b\n")
        rc, out = self.run_main()
        self.assertEqual(rc, 1)
        self.assertIn(":2: duplicate key QUASARANK_DATABASE_URL (first declared on line 1)", out)

    @unittest.skipUnless(os.name == "posix", "POSIX modes")
    def test_mode_and_symlink_fail_closed(self):
        self.write_local("QUASARANK_DATABASE_URL=x\n", mode=0o644)
        rc, out = self.run_main()
        self.assertEqual(rc, 1)
        self.assertIn("mode 0644, want 0600", out)
        real = self.tmp / "real.env"
        real.write_text("QUASARANK_DATABASE_URL=x\n")
        os.chmod(real, 0o600)
        link = self.tmp / "link.env"
        link.symlink_to(real)
        rc, out = self.run_main(local=link)
        self.assertEqual(rc, 1)
        self.assertIn("not a symlink", out)

    def test_unparseable_content_fails_without_echo(self):
        with self.subTest("binary"):
            self.write_local(b"QUASARANK_DATABASE_URL=\xff canary-bin-0451\n")
            rc, out = self.run_main()
            self.assertEqual(rc, 1)
            self.assertIn("not valid UTF-8", out)
            self.assertNotIn("canary-", out)
        with self.subTest("raw"):
            self.write_local("canary-raw-0451\n")
            rc, out = self.run_main()
            self.assertEqual(rc, 1)
            self.assertIn(":1: not a KEY=VALUE assignment", out)
            self.assertNotIn("canary-", out)
        with self.subTest("unreadable"):
            if os.name != "posix" or os.geteuid() == 0:
                self.skipTest("needs a non-root POSIX user")
            self.write_local("QUASARANK_DATABASE_URL=x\n", mode=0o000)
            rc, out = self.run_main()
            self.assertEqual(rc, 1)
            self.assertIn("unreadable (", out)
            self.assertNotIn("canary-", out)

    def test_bom_and_crlf_are_tolerated(self):
        self.write_local("\ufeffQUASARANK_DATABASE_URL=x\r\nQUASARANK_OPENROUTER_API_KEY=y\r\n")
        rc, out = self.run_main()
        self.assertEqual(rc, 0, out)

    def test_absent_env_local_validates_example(self):
        absent = self.tmp / "absent"
        rc, out = self.run_main(local=absent)
        self.assertEqual(rc, 0, out)
        self.assertIn("no .env.local", out)
        self.example.write_text(EXAMPLE + "LAB_X=\n")
        rc, out = self.run_main(local=absent)
        self.assertEqual(rc, 1)
        self.assertIn("non-canonical key LAB_X", out)
        self.example.write_text(EXAMPLE + "QUASARANK_DATABASE_URL=\n")
        rc, out = self.run_main(local=absent)
        self.assertEqual(rc, 1)
        self.assertIn("duplicate key", out)
        self.example.unlink()
        rc, out = self.run_main(local=absent)
        self.assertEqual(rc, 1)
        self.assertIn("missing .env.example", out)

    def test_repo_example_is_self_consistent(self):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            rc = mod.main(["--example", str(REPO / ".env.example"),
                           "--env-file", str(self.tmp / "absent")])
        self.assertEqual(rc, 0, out.getvalue())


if __name__ == "__main__":
    unittest.main()
