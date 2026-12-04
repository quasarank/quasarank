"""Pins the dead-code allowlist (scripts/dead-code-allowlist.txt).

Runs offline over fixture text and the committed allowlist only; it never
invokes the Go toolchain. The live gate feeds `deadcode ./...` output through
_dead_code.check() by hand, as described in the module docstring.
"""
import unittest

import _dead_code
from _dead_code import ALLOWLIST_PATH, REASONS, check, parse_allowlist, parse_dead, validate_allowlist

_UNREACHABLE = "unreachable" + " func"

DEAD_FIXTURE = "\n".join(
    [
        f"internal/infra/netguard/guard.go:91:6: {_UNREACHABLE}: WithResolver",
        f"internal/infra/filecache/store.go:44:6: {_UNREACHABLE}: WithClock",
        f"internal/app/opportunities/service.go:145:6: {_UNREACHABLE}: WithClock",
        f"internal/transport/http/server.go:295:18: {_UNREACHABLE}: Server.Handler",
        f"internal/testutil/fakeclock/fakeclock.go:24:6: {_UNREACHABLE}: New",
        f"internal/testutil/testmain.go:35:6: {_UNREACHABLE}: RunMain",
        "",
    ]
)

ALLOW_FIXTURE = "\n".join(
    [
        "internal/infra/netguard:WithResolver  # test seam",
        "internal/infra/filecache:WithClock  # test seam",
        "internal/app/opportunities:WithClock  # test seam",
        "internal/transport/http:Server.Handler  # test seam",
        "internal/testutil/...:*  # test seam",
        "",
    ]
)


class ParseTests(unittest.TestCase):
    def test_parse_dead_reads_package_dir_and_name(self):
        dead = parse_dead(DEAD_FIXTURE)
        self.assertIn(("internal/infra/netguard", "WithResolver"), dead)
        self.assertIn(("internal/transport/http", "Server.Handler"), dead)
        self.assertEqual(len(dead), 6)

    def test_parse_dead_ignores_noise_lines(self):
        self.assertEqual(parse_dead("go: downloading x\n\nwarning: something\n"), [])

    def test_parse_allowlist_reads_scope_ident_reason(self):
        entries = parse_allowlist(ALLOW_FIXTURE)
        self.assertEqual(len(entries), 5)
        self.assertEqual(entries[0].scope, "internal/infra/netguard")
        self.assertEqual(entries[0].ident, "WithResolver")
        self.assertEqual(entries[0].reason, "test seam")


class CheckTests(unittest.TestCase):
    def test_allowlisted_names_pass(self):
        result = check(DEAD_FIXTURE, ALLOW_FIXTURE)
        self.assertEqual(result.unlisted, [])
        self.assertEqual(result.stale, [])
        self.assertTrue(result.ok)

    def test_unknown_name_fails(self):
        dead = DEAD_FIXTURE + f"internal/app/context/service.go:43:6: {_UNREACHABLE}: WithLogger\n"
        result = check(dead, ALLOW_FIXTURE)
        self.assertEqual(result.unlisted, ["internal/app/context:WithLogger"])
        self.assertEqual(result.stale, [])
        self.assertFalse(result.ok)

    def test_same_name_in_another_package_is_not_covered(self):
        allow = ALLOW_FIXTURE.replace("internal/app/opportunities:WithClock  # test seam\n", "")
        result = check(DEAD_FIXTURE, allow)
        self.assertEqual(result.unlisted, ["internal/app/opportunities:WithClock"])

    def test_stale_entry_is_reported(self):
        allow = ALLOW_FIXTURE + "internal/infra/sqlite:MigrateDownTo  # test seam\n"
        result = check(DEAD_FIXTURE, allow)
        self.assertEqual(result.unlisted, [])
        self.assertEqual(result.stale, ["internal/infra/sqlite:MigrateDownTo"])
        self.assertFalse(result.ok)

    def test_recursive_wildcard_covers_subpackages_only_under_its_root(self):
        dead = DEAD_FIXTURE + f"internal/testutilx/a.go:1:1: {_UNREACHABLE}: Helper\n"
        result = check(dead, ALLOW_FIXTURE)
        self.assertEqual(result.unlisted, ["internal/testutilx:Helper"])

    def test_stale_wildcard_is_reported(self):
        allow = ALLOW_FIXTURE + "internal/archtest/...:*  # test seam\n"
        result = check(DEAD_FIXTURE, allow)
        self.assertEqual(result.stale, ["internal/archtest/...:*"])


class ValidateTests(unittest.TestCase):
    def test_fixture_is_valid(self):
        self.assertEqual(validate_allowlist(ALLOW_FIXTURE), [])

    def test_bad_format_is_rejected(self):
        problems = validate_allowlist("internal/x:Name # \n")
        self.assertEqual(len(problems), 1)
        self.assertIn("line 1", problems[0])

    def test_comment_only_line_is_rejected(self):
        self.assertEqual(len(validate_allowlist("# heading\n")), 1)

    def test_unknown_reason_is_rejected(self):
        problems = validate_allowlist("internal/x:Name  # nice to have\n")
        self.assertEqual(len(problems), 1)
        self.assertIn("reason", problems[0])

    def test_duplicate_is_rejected(self):
        line = "internal/x:Name  # test seam\n"
        problems = validate_allowlist(line + line)
        self.assertEqual(len(problems), 1)
        self.assertIn("duplicate", problems[0])

    def test_wildcard_needs_recursive_scope_and_vice_versa(self):
        self.assertEqual(len(validate_allowlist("internal/x:*  # test seam\n")), 1)
        self.assertEqual(len(validate_allowlist("internal/x/...:Name  # test seam\n")), 1)


class RealAllowlistTests(unittest.TestCase):
    def setUp(self):
        self.text = ALLOWLIST_PATH.read_text(encoding="utf-8")

    def test_reason_vocabulary_is_fixed(self):
        self.assertEqual(REASONS, ("test seam", "consumed by plan", "public contract", "owner-kept"))

    def test_every_line_is_valid(self):
        self.assertEqual(validate_allowlist(self.text), [])

    def test_is_not_empty_and_has_no_blank_lines(self):
        lines = self.text.splitlines()
        self.assertTrue(lines)
        self.assertNotIn("", [line.strip() for line in lines])

    def test_owner_kept_injection_is_listed(self):
        keys = {e.key: e.reason for e in parse_allowlist(self.text)}
        self.assertEqual(keys.get("internal/transport/mcp:WithInjectedProjectID"), "owner-kept")

    def test_d6_seams_are_listed(self):
        keys = {e.key for e in parse_allowlist(self.text)}
        for key in (
            "internal/infra/netguard:NewTestClientAllowLoopback",
            "internal/infra/postgres:AcquireTestDBLock",
            "internal/infra/sqlite:MigrateDownTo",
            "internal/infra/postgres:MigrateDownTo",
            "internal/transport/http:Server.Handler",
            "internal/testutil/...:*",
            "internal/archtest/...:*",
            "internal/app/audit/badseotest/...:*",
        ):
            self.assertIn(key, keys)

    def test_module_never_shells_out(self):
        source = _dead_code.__file__
        with open(source, encoding="utf-8") as fh:
            text = fh.read()
        for token in ("sub" + "process", "os." + "system", "os." + "popen"):
            self.assertNotIn(token, text)


if __name__ == "__main__":
    unittest.main()
