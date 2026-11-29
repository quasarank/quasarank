import contextlib
import io
import os
import re
import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

from _load import SCRIPTS_DIR, load_script

DEV = "postgres://quasarank:pw-for-test@127.0.0.1:7813/quasarank?sslmode=disable"
TEST = "postgres://quasarank:pw-for-test@127.0.0.1:7813/quasarank_test?sslmode=disable"
PROVIDER = "QUASARANK_DB_PROVIDER=postgres"
LEGACY = re.compile(
    r"^\s*(#\s*)?(export\s+)?(LAB_DB_PROVIDER|LAB_DATABASE_URL|DATABASE_URL|LAB_TEST_DATABASE_URL)\s*=", re.M)
HEADER = "# --- Storage & Database ---"

FAKE_ADMIN = """#!/usr/bin/env bash
# Records argv one per line, swallows the SQL on stdin.
log="${FAKE_LOG:?}"
if [[ "$(basename "$0")" == docker && " $* " == *" ps "* ]]; then
  echo abc123
  exit 0
fi
printf '%s\\n' "$(basename "$0")" "$@" > "${log}"
cat > /dev/null
"""


class DbInitTest(unittest.TestCase):
    def _setup(self, tmp):
        app = Path(tmp) / "check out with spaces" / "app"
        (app / "scripts").mkdir(parents=True)
        shutil.copy2(SCRIPTS_DIR / "db-init.sh", app / "scripts" / "db-init.sh")
        shutil.copy2(SCRIPTS_DIR.parent / ".env.example", app / ".env.example")
        (app / "compose.yaml").write_text("services: {}\n", encoding="utf-8")
        fakebin = Path(tmp) / "fake bin"
        fakebin.mkdir()
        for name in ("docker", "fakepsql"):
            tool = fakebin / name
            tool.write_text(FAKE_ADMIN, encoding="utf-8")
            tool.chmod(tool.stat().st_mode | stat.S_IXUSR)
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("QUASARANK_", "LAB_", "PG_"))}
        env.update(
            PATH=f"{fakebin}{os.pathsep}{os.environ.get('PATH', '')}",
            FAKE_LOG=str(Path(tmp) / "argv.log"),
            ENV_FILE=str(Path(tmp) / "out.env"),
            QUASARANK_PG_PASSWORD="pw-for-test",
        )
        return app, env

    def _run(self, app, env):
        return subprocess.run(
            ["bash", str(app / "scripts" / "db-init.sh")],
            env=env, capture_output=True, text=True, timeout=30,
        )

    def test_compose_branch_survives_spaces_in_checkout_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            argv = Path(env["FAKE_LOG"]).read_text(encoding="utf-8").splitlines()
            self.assertEqual(argv[:9], [
                "docker", "compose", "-f", str(app / "compose.yaml"),
                "exec", "-T", "postgres", "psql", "-U",
            ])
            self.assertIn("ON_ERROR_STOP=1", argv)
            written = Path(env["ENV_FILE"]).read_text(encoding="utf-8")
            self.assertIn("@127.0.0.1:7813/quasarank_test?sslmode=disable", written)

    def test_user_supplied_admin_command_string_is_split(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            env["PG_ADMIN_CMD"] = "fakepsql -h 127.0.0.1 -U postgres"
            env["QUASARANK_PG_PORT"] = "7813"
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            argv = Path(env["FAKE_LOG"]).read_text(encoding="utf-8").splitlines()
            self.assertEqual(argv[:5], ["fakepsql", "-h", "127.0.0.1", "-U", "postgres"])

    def _expected_seed(self, app):
        out = []
        saw_provider = False
        for line in (app / ".env.example").read_text(encoding="utf-8").splitlines():
            if line == "# QUASARANK_DB_PROVIDER=sqlite":
                line = PROVIDER
                saw_provider = True
            elif line == "QUASARANK_DATABASE_URL=":
                line = "QUASARANK_DATABASE_URL=" + DEV
            elif line == "# QUASARANK_TEST_DATABASE_URL=":
                line = "QUASARANK_TEST_DATABASE_URL=" + TEST
            out.append(line)
        self.assertTrue(saw_provider, ".env.example missing # QUASARANK_DB_PROVIDER=sqlite")
        return out

    def test_absent_env_file_is_seeded_from_example(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            out = Path(env["ENV_FILE"])
            self.assertEqual(stat.S_IMODE(out.stat().st_mode), 0o600)
            written = out.read_text(encoding="utf-8")
            self.assertIsNone(LEGACY.search(written))
            self.assertEqual(written.splitlines(), self._expected_seed(app))

    def test_existing_env_file_updates_quasarank_db_keys_in_place(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            keep = [
                HEADER, "# QUASARANK_DB_MAX_CONNS=10", "",
                "QUASARANK_OPENROUTER_API_KEY=canary-openrouter-0451",
                "export QUASARANK_DATAFORSEO_LOGIN=canary-login-0451", "# a user note",
            ]
            src = [
                HEADER,
                "# QUASARANK_DB_PROVIDER=sqlite",
                "export QUASARANK_DATABASE_URL=postgres://old:pw@127.0.0.1:7813/old",
                "# QUASARANK_TEST_DATABASE_URL=",
                "# QUASARANK_DB_MAX_CONNS=10", "",
                "QUASARANK_OPENROUTER_API_KEY=canary-openrouter-0451",
                "export QUASARANK_DATAFORSEO_LOGIN=canary-login-0451", "# a user note",
            ]
            out = Path(env["ENV_FILE"])
            out.write_text("\n".join(src) + "\n", encoding="utf-8")
            out.chmod(0o644)
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(stat.S_IMODE(out.stat().st_mode), 0o600)
            lines = out.read_text(encoding="utf-8").splitlines()
            prov = [i for i, l in enumerate(lines) if l.startswith("QUASARANK_DB_PROVIDER=")]
            dev = [i for i, l in enumerate(lines) if l.startswith("QUASARANK_DATABASE_URL=")]
            test = [i for i, l in enumerate(lines) if l.startswith("QUASARANK_TEST_DATABASE_URL=")]
            self.assertEqual(len(prov), 1)
            self.assertEqual(len(dev), 1)
            self.assertEqual(len(test), 1)
            self.assertEqual(lines[prov[0]], PROVIDER)
            self.assertEqual(lines[dev[0]], "QUASARANK_DATABASE_URL=" + DEV)
            self.assertEqual(lines[test[0]], "QUASARANK_TEST_DATABASE_URL=" + TEST)
            self.assertEqual(dev[0], prov[0] + 1)
            self.assertEqual(test[0], dev[0] + 1)
            rest = [l for i, l in enumerate(lines) if i not in (prov[0], dev[0], test[0])]
            self.assertEqual(rest, keep)
            self.assertNotIn("canary-", proc.stdout)
            self.assertNotIn("canary-", proc.stderr)
            align = load_script("env-align-check")
            buf = io.StringIO()
            with contextlib.redirect_stdout(buf):
                rc = align.main(["--example", str(app / ".env.example"), "--env-file", str(out)])
            self.assertEqual(rc, 0, buf.getvalue())
            self.assertIn("PASS", buf.getvalue())

    def test_duplicate_slots_collapse_to_template_slots(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            example = (app / ".env.example").read_text(encoding="utf-8")
            Path(env["ENV_FILE"]).write_text(
                example + "QUASARANK_DB_PROVIDER=sqlite\n"
                + "QUASARANK_TEST_DATABASE_URL=postgres://old\n"
                + "export QUASARANK_DATABASE_URL=postgres://old2\n", encoding="utf-8")
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            written = Path(env["ENV_FILE"]).read_text(encoding="utf-8")
            self.assertEqual(written.splitlines(), self._expected_seed(app))

    def test_missing_slots_are_inserted_after_header_or_on_top(self):
        dev_line = "QUASARANK_DATABASE_URL=" + DEV
        test_line = "QUASARANK_TEST_DATABASE_URL=" + TEST
        cases = {
            "header": (HEADER + "\nQUASARANK_PORT=7810\n",
                       [HEADER, PROVIDER, dev_line, test_line, "QUASARANK_PORT=7810"]),
            "no header": ("QUASARANK_PORT=7810\n",
                          [HEADER, PROVIDER, dev_line, test_line, "", "QUASARANK_PORT=7810"]),
        }
        for name, (src, want) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                app, env = self._setup(tmp)
                Path(env["ENV_FILE"]).write_text(src, encoding="utf-8")
                proc = self._run(app, env)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                got = Path(env["ENV_FILE"]).read_text(encoding="utf-8").splitlines()
                self.assertEqual(got, want)

    def test_password_reuse_inspects_first_active_assignment_only(self):
        base = "@127.0.0.1:7813/quasarank{}?sslmode=disable"
        cases = {
            "dev beats test": (
                ("QUASARANK_TEST_DATABASE_URL=postgres://quasarank:test-pw" + base.format("_test") + "\n"
                 + "QUASARANK_DATABASE_URL=postgres://quasarank:dev%2Fpw" + base.format("") + "\n").encode("utf-8"),
                "quasarank:dev%2Fpw@",
                ("dev%2Fpw", "dev/pw", "test-pw"),
            ),
            "first active non-postgres ignores duplicate": (
                ("QUASARANK_DATABASE_URL=sqlite:///tmp/x\n"
                 + "QUASARANK_DATABASE_URL=postgres://quasarank:stale-dup" + base.format("") + "\n"
                 + "QUASARANK_TEST_DATABASE_URL=postgres://quasarank:test-pw" + base.format("_test") + "\n").encode("utf-8"),
                "quasarank:test-pw@",
                ("stale-dup", "test-pw"),
            ),
            "quoted and inline comment with crlf": (
                ('QUASARANK_DATABASE_URL="postgres://quasarank:quoted%2Fpw' + base.format("") + '" # comment\r\n').encode("utf-8"),
                "quasarank:quoted%2Fpw@",
                ("quoted%2Fpw", "quoted/pw"),
            ),
            "single-quoted with inline comment": (
                ("QUASARANK_DATABASE_URL='postgres://quasarank:single%2Fpw" + base.format("") + "' # comment\n").encode("utf-8"),
                "quasarank:single%2Fpw@",
                ("single%2Fpw", "single/pw"),
            ),
            "unquoted inline comment": (
                ("QUASARANK_DATABASE_URL=postgres://quasarank:inline-pw" + base.format("") + " # comment\n").encode("utf-8"),
                "quasarank:inline-pw@",
                ("inline-pw",),
            ),
            "inline comment only on active dev falls back to test": (
                ("QUASARANK_DATABASE_URL= # postgres://quasarank:comment-pw" + base.format("") + "\n"
                 + "QUASARANK_TEST_DATABASE_URL=postgres://quasarank:fallback-pw" + base.format("_test") + "\n").encode("utf-8"),
                "quasarank:fallback-pw@",
                ("comment-pw", "fallback-pw"),
            ),
        }
        for name, (src, want, secrets) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                app, env = self._setup(tmp)
                del env["QUASARANK_PG_PASSWORD"]
                Path(env["ENV_FILE"]).write_bytes(src)
                proc = self._run(app, env)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                lines = Path(env["ENV_FILE"]).read_text(encoding="utf-8").splitlines()
                dev = [l for l in lines if l.startswith("QUASARANK_DATABASE_URL=")]
                self.assertEqual(len(dev), 1)
                self.assertIn(want, dev[0])
                if name == "first active non-postgres ignores duplicate":
                    self.assertNotIn("stale-dup", dev[0])
                for text in (proc.stdout, proc.stderr):
                    for secret in secrets:
                        self.assertNotIn(secret, text)

    def test_bom_prefixed_env_file_is_updated_without_duplicates(self):
        bom = b"\xef\xbb\xbf"
        tail = "# --- Storage & Database ---\n# QUASARANK_DB_MAX_CONNS=10\n"
        with self.subTest("update"), tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            Path(env["ENV_FILE"]).write_bytes(
                bom + ("QUASARANK_DATABASE_URL=" + DEV + "\nexport QUASARANK_DATABASE_URL=postgres://old\n" + tail).encode())
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            raw = Path(env["ENV_FILE"]).read_bytes()
            self.assertFalse(raw.startswith(bom))
            lines = raw.decode("utf-8").splitlines()
            self.assertEqual([l for l in lines if l.startswith("QUASARANK_DATABASE_URL=")],
                             ["QUASARANK_DATABASE_URL=" + DEV])
            self.assertEqual([l for l in lines if l.startswith("QUASARANK_TEST_DATABASE_URL=")],
                             ["QUASARANK_TEST_DATABASE_URL=" + TEST])
            self.assertEqual([l for l in lines if l.startswith("QUASARANK_DB_PROVIDER=")],
                             [PROVIDER])
        with self.subTest("password reuse"), tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            del env["QUASARANK_PG_PASSWORD"]
            Path(env["ENV_FILE"]).write_bytes(bom + (
                "QUASARANK_DATABASE_URL=postgres://quasarank:bom-pw@127.0.0.1:7813/quasarank?sslmode=disable\n"
            ).encode())
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            lines = Path(env["ENV_FILE"]).read_text(encoding="utf-8").splitlines()
            dev = [l for l in lines if l.startswith("QUASARANK_DATABASE_URL=")]
            self.assertEqual(len(dev), 1)
            self.assertIn("quasarank:bom-pw@", dev[0])
            self.assertNotIn("bom-pw", proc.stdout + proc.stderr)

    def test_crlf_header_is_reused(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            Path(env["ENV_FILE"]).write_bytes(
                b"# --- Storage & Database ---\r\nQUASARANK_PORT=7810\r\n")
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            lines = Path(env["ENV_FILE"]).read_text(encoding="utf-8").splitlines()
            idx = [i for i, l in enumerate(lines) if l.rstrip() == HEADER]
            self.assertEqual(len(idx), 1)
            self.assertEqual(lines[idx[0] + 1], PROVIDER)
            self.assertTrue(lines[idx[0] + 2].startswith("QUASARANK_DATABASE_URL="))
            self.assertTrue(lines[idx[0] + 3].startswith("QUASARANK_TEST_DATABASE_URL="))

    def test_ignores_legacy_lab_pg_and_lab_dsn_vars(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            del env["QUASARANK_PG_PASSWORD"]
            env.update(
                LAB_PG_ROLE="badrole",
                LAB_PG_HOST="10.0.0.1",
                LAB_PG_PORT="9999",
                LAB_PG_PASSWORD="legacy-pw",
            )
            out = Path(env["ENV_FILE"])
            out.write_text(
                "LAB_DATABASE_URL=postgres://quasarank:legacy-dsn-pw@127.0.0.1:7813/quasarank?sslmode=disable\n",
                encoding="utf-8",
            )
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("Provisioned PostgreSQL role 'quasarank'", proc.stdout)
            self.assertNotIn("badrole", proc.stdout + proc.stderr)
            lines = out.read_text(encoding="utf-8").splitlines()
            dev = [l for l in lines if l.startswith("QUASARANK_DATABASE_URL=")]
            test = [l for l in lines if l.startswith("QUASARANK_TEST_DATABASE_URL=")]
            self.assertEqual(len(dev), 1)
            self.assertEqual(len(test), 1)
            self.assertRegex(
                dev[0],
                r"^QUASARANK_DATABASE_URL=postgres://quasarank:[0-9a-f]{32}@127\.0\.0\.1:7813/quasarank\?sslmode=disable$",
            )
            self.assertRegex(
                test[0],
                r"^QUASARANK_TEST_DATABASE_URL=postgres://quasarank:[0-9a-f]{32}@127\.0\.0\.1:7813/quasarank_test\?sslmode=disable$",
            )
            for forbidden in ("legacy-pw", "legacy-dsn-pw", "badrole", "10.0.0.1", ":9999"):
                self.assertNotIn(forbidden, dev[0])
                self.assertNotIn(forbidden, test[0])

    def test_missing_example_fails_before_provisioning(self):
        with tempfile.TemporaryDirectory() as tmp:
            app, env = self._setup(tmp)
            (app / ".env.example").unlink()
            proc = self._run(app, env)
            self.assertEqual(proc.returncode, 1)
            self.assertIn(".env.example", proc.stderr)
            self.assertFalse(Path(env["FAKE_LOG"]).exists())


if __name__ == "__main__":
    unittest.main()
