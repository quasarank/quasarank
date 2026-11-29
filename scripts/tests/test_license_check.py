import contextlib
import io
import json
import tempfile
import unittest
from collections import Counter
from pathlib import Path

from _load import load_script

lc = load_script("license-check")

MIT_TEXT = (
    "MIT License\n\nCopyright (c) 2026 Quasarank Contributors\n\n"
    "Permission is hereby granted, free of charge, to any person obtaining a copy\n"
    "of this software and associated documentation files (the \"Software\"), to deal\n"
)
BSD3_TEXT = (
    "Redistribution and use in source and binary forms, with or without\n"
    "modification, are permitted provided that the following conditions are met:\n"
    "Neither the name of the copyright holder nor the names of its contributors\n"
)
GPL_TEXT = "GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n"
APACHE_TEXT = "Apache License\n Version 2.0, January 2004\n"


def write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def make_web(root: Path, lock_packages: dict, dev: dict) -> None:
    write(root / "web" / "package.json", json.dumps({"name": "w", "devDependencies": dev}))
    write(root / "web" / "package-lock.json", json.dumps({"packages": lock_packages}))


SQLITE_PD_TEXT = (
    "SQLite Is Public Domain\n\n"
    "All of the code and documentation in SQLite has been dedicated to the public\n"
    "domain by the authors. Anyone is free to copy, modify, publish, use,\n"
    "compile, sell, or distribute the original SQLite code, either in source code\n"
    "form or as a compiled binary, for any purpose, commercial or non-commercial,\n"
    "and by any means.\n"
)
MPL2_FULL_EXCERPT = (
    "Mozilla Public License, version 2.0\n\n"
    "1.12. \"Secondary License\"\n"
    "      means either the GNU General Public License, Version 2.0, the GNU Lesser\n"
    "      General Public License, Version 2.1, the GNU Affero General Public\n"
    "      License, Version 3.0, or any later versions of those licenses.\n"
)
MEMORY_LOGO_NOTICE = "https://commons.wikimedia.org/wiki/File:Memory_infra_logo.png\n"


class ClassifyTest(unittest.TestCase):
    def test_known_families(self):
        cases = {
            "Permission is hereby granted, free of charge, to any person": "MIT",
            "Apache License\n Version 2.0": "Apache-2.0",
            "Redistribution and use in source and binary forms ... Neither the name": "BSD-3-Clause",
            "Redistribution and use in source and binary forms ... conditions": "BSD-2-Clause",
            "Permission to use, copy, modify, and/or distribute this software for any purpose": "ISC",
            "Mozilla Public License Version 2.0": "MPL-2.0",
            MPL2_FULL_EXCERPT: "MPL-2.0",
            "The author disclaims copyright to this source code.": "Public-Domain",
            SQLITE_PD_TEXT: "Public-Domain",
            "GNU GENERAL PUBLIC LICENSE": "GPL",
            "GNU LESSER GENERAL PUBLIC LICENSE": "LGPL",
            "GNU AFFERO GENERAL PUBLIC LICENSE": "AGPL",
            "Server Side Public License": "SSPL",
            "Business Source License": "BUSL",
            "All rights reserved.": "UNKNOWN",
            MEMORY_LOGO_NOTICE: "UNKNOWN",
        }
        for text, want in cases.items():
            with self.subTest(want=want):
                self.assertEqual(lc.classify(text), want)
        self.assertEqual(lc.classify("  apache   LICENSE\n\tversion 2.0 "), "Apache-2.0")

    def test_copyleft_beats_permissive_and_mpl_secondary_clause(self):
        self.assertEqual(
            lc.classify(MPL2_FULL_EXCERPT + "\n" + GPL_TEXT),
            "GPL",
        )
        self.assertEqual(
            lc.classify(MPL2_FULL_EXCERPT + "\nGNU Affero General Public License Version 3"),
            "AGPL",
        )
        self.assertEqual(
            lc.classify(
                "means either the GNU General Public License, Version 2.0, the GNU Lesser "
                "General Public License, Version 2.1, the GNU Affero General Public "
                "License, Version 3.0, or any later versions of those licenses."
            ),
            "AGPL",
        )
        self.assertEqual(
            lc.classify("The author disclaims copyright to this source code.\n" + GPL_TEXT),
            "GPL",
        )
        self.assertIn("Public-Domain", lc.GO_ALLOWED)
        for bad in ("GPL", "LGPL", "AGPL", "SSPL", "BUSL", "UNKNOWN"):
            self.assertNotIn(bad, lc.GO_ALLOWED)


class SpdxTest(unittest.TestCase):
    def test_expressions(self):
        allowed = lc.NPM_ALLOWED
        for expr in ["MIT", "(MIT OR GPL-3.0)", "Apache-2.0 WITH LLVM-exception",
                     "(MIT OR Apache-2.0) AND BSD-3-Clause"]:
            with self.subTest(expr=expr):
                self.assertTrue(lc.spdx_allowed(expr, allowed))
        for expr in ["MIT AND GPL-3.0", "GPL-2.0+", "", "MIT OR", "UNLICENSED",
                     "SEE LICENSE IN LICENSE.txt", "(MIT"]:
            with self.subTest(expr=expr):
                self.assertFalse(lc.spdx_allowed(expr, allowed))


def go_fixture(root: Path, cache: Path, extra_go_mod: str = "") -> None:
    write(root / "go.mod", (
        "module example.com/fixture\n\ngo 1.26.5\n\n"
        "require (\n"
        "\texample.com/okmit v1.0.0\n"
        "\texample.com/Upper v1.2.3 // indirect\n"
        "\texample.com/gpl v0.1.0\n"
        "\texample.com/missing v1.0.0\n"
        ")\n\nrequire github.com/lib/pq v1.10.9\n" + extra_go_mod))
    write(cache / "example.com" / "okmit@v1.0.0" / "LICENSE", MIT_TEXT)
    write(cache / "example.com" / "!upper@v1.2.3" / "LICENSE.md", BSD3_TEXT)
    write(cache / "example.com" / "gpl@v0.1.0" / "COPYING", GPL_TEXT)
    write(cache / "github.com" / "lib" / "pq@v1.10.9" / "LICENSE", MIT_TEXT)


class CheckTest(unittest.TestCase):
    def test_check_fixture_tree(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = Path(tmp) / "root", Path(tmp) / "cache"
            go_fixture(root, cache)
            make_web(root, {
                "": {"name": "w"},
                "node_modules/a": {"license": "MIT"},
                "node_modules/b": {"license": "(MIT OR GPL-3.0)"},
                "node_modules/c": {"license": "GPL-3.0"},
                "node_modules/d": {},
            }, {"x": "1.0.0-beta.2"})
            summary, violations = lc.check(root, cache)
            self.assertEqual(summary, {"go_modules": 5, "npm_packages": 4})
            rules = Counter(v.split("[", 1)[1].split("]", 1)[0] for v in violations)
            self.assertEqual(rules, Counter({
                "license-root": 1, "license-go": 2, "gomod-forbidden": 1,
                "license-npm": 2, "npm-prerelease": 1}))
            self.assertEqual(violations, sorted(violations))
            missing = [v for v in violations if "example.com/missing" in v]
            self.assertEqual(len(missing), 1)
            self.assertIn("go mod download", missing[0])
            for name in ("okmit", "Upper", "node_modules/a", "node_modules/b"):
                self.assertFalse(any(name in v for v in violations), name)

    def test_replace_directive_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = Path(tmp) / "root", Path(tmp) / "cache"
            write(root / "LICENSE", MIT_TEXT)
            write(root / "go.mod", "module example.com/f\n\nreplace example.com/x => ../x\n")
            make_web(root, {"": {}}, {})
            _, violations = lc.check(root, cache)
            self.assertEqual(len(violations), 1)
            self.assertIn("[license-go]", violations[0])
            self.assertIn("replace", violations[0])

    def test_root_license_must_be_mit(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = Path(tmp) / "root", Path(tmp) / "cache"
            write(root / "LICENSE", APACHE_TEXT)
            write(root / "go.mod", "module example.com/f\n")
            make_web(root, {"": {}}, {})
            _, violations = lc.check(root, cache)
            self.assertEqual(len(violations), 1)
            self.assertIn("[license-root]", violations[0])

    def test_main_exit_codes(self):
        with tempfile.TemporaryDirectory() as tmp:
            clean, cache = Path(tmp) / "clean", Path(tmp) / "cache"
            write(clean / "LICENSE", MIT_TEXT)
            write(clean / "go.mod", "module example.com/f\n\nrequire example.com/okmit v1.0.0\n")
            write(cache / "example.com" / "okmit@v1.0.0" / "LICENSE", MIT_TEXT)
            make_web(clean, {"": {}, "node_modules/a": {"license": "MIT"}}, {})
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = lc.main(["--root", str(clean), "--gomodcache", str(cache)])
            self.assertEqual(code, 0)
            self.assertTrue(out.getvalue().startswith("license-check: PASS (go modules: "))

            bad = Path(tmp) / "bad"
            go_fixture(bad, cache)
            make_web(bad, {"": {}}, {})
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = lc.main(["--root", str(bad), "--gomodcache", str(cache)])
            self.assertEqual(code, 1)
            self.assertTrue(out.getvalue().splitlines()[-1].startswith("license-check: FAIL ("))


def rules_of(violations):
    return Counter(v.split("[", 1)[1].split("]", 1)[0] for v in violations)


def clean_root(tmp: str):
    root, cache = Path(tmp) / "root", Path(tmp) / "cache"
    write(root / "LICENSE", MIT_TEXT)
    write(root / "go.mod", "module example.com/f\n")
    make_web(root, {"": {}}, {})
    return root, cache


class FailClosedTest(unittest.TestCase):
    def assert_single(self, tmp, rule, fragment=None):
        root, cache = tmp
        _, violations = lc.check(root, cache)
        self.assertEqual(rules_of(violations), Counter({rule: 1}), violations)
        if fragment:
            self.assertIn(fragment, violations[0])

    def test_missing_inputs(self):
        for rel, rule in (("go.mod", "license-go"), ("web/package.json", "license-npm"),
                          ("web/package-lock.json", "license-npm")):
            with self.subTest(rel=rel), tempfile.TemporaryDirectory() as tmp:
                root, cache = clean_root(tmp)
                (root / rel).unlink()
                self.assert_single((root, cache), rule, rel)

    def test_malformed_json(self):
        for rel in ("web/package.json", "web/package-lock.json"):
            with self.subTest(rel=rel), tempfile.TemporaryDirectory() as tmp:
                root, cache = clean_root(tmp)
                write(root / rel, "{not json")
                self.assert_single((root, cache), "license-npm", rel)

    def test_wrong_json_shapes(self):
        shapes = {
            "web/package-lock.json": ['[]', '{"packages": []}', '{"packages": {"node_modules/a": "MIT"}}'],
            "web/package.json": ['[]', '{"devDependencies": []}'],
        }
        for rel, texts in shapes.items():
            for text in texts:
                with self.subTest(rel=rel, text=text), tempfile.TemporaryDirectory() as tmp:
                    root, cache = clean_root(tmp)
                    write(root / rel, text)
                    self.assert_single((root, cache), "license-npm", rel)

    def test_non_utf8_go_mod(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = clean_root(tmp)
            (root / "go.mod").write_bytes(b"module \xff\xfe\n")
            self.assert_single((root, cache), "license-go", "go.mod")

    def test_go_env_failure_is_reported(self):
        import subprocess
        from unittest import mock
        with tempfile.TemporaryDirectory() as tmp:
            root, _ = clean_root(tmp)
            for exc in (FileNotFoundError("go"), subprocess.CalledProcessError(1, "go")):
                with self.subTest(exc=type(exc).__name__):
                    out = io.StringIO()
                    with mock.patch.object(lc.subprocess, "run", side_effect=exc), \
                            contextlib.redirect_stdout(out):
                        code = lc.main(["--root", str(root)])
                    lines = out.getvalue().splitlines()
                    self.assertEqual(code, 1)
                    self.assertEqual(len(lines), 2, lines)
                    self.assertIn("[license-go]", lines[0])
                    self.assertEqual(lines[1], "license-check: FAIL (1 violations)")

    def test_modernc_sqlite_and_memory_notices(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = clean_root(tmp)
            write(root / "go.mod", (
                "module example.com/f\n\nrequire (\n"
                "\tmodernc.org/sqlite v1.63.0\n"
                "\tmodernc.org/memory v1.12.1\n"
                ")\n"
            ))
            write(cache / "modernc.org" / "sqlite@v1.63.0" / "LICENSE", BSD3_TEXT)
            write(cache / "modernc.org" / "sqlite@v1.63.0" / "LICENSE-SQLITE", SQLITE_PD_TEXT)
            write(cache / "modernc.org" / "sqlite@v1.63.0" / "LICENSE-3RD-PARTY.md", MPL2_FULL_EXCERPT)
            write(cache / "modernc.org" / "memory@v1.12.1" / "LICENSE", BSD3_TEXT)
            write(cache / "modernc.org" / "memory@v1.12.1" / "LICENSE-LOGO", MEMORY_LOGO_NOTICE)
            _, violations = lc.check(root, cache)
            self.assertEqual(violations, [])

    def test_noncode_asset_notice_fails_closed_on_tamper_or_missing_code_license(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, cache = clean_root(tmp)
            write(root / "go.mod", "module example.com/f\n\nrequire modernc.org/memory v1.12.1\n")
            write(cache / "modernc.org" / "memory@v1.12.1" / "LICENSE", BSD3_TEXT)
            write(cache / "modernc.org" / "memory@v1.12.1" / "LICENSE-LOGO", "All rights reserved.\n")
            self.assert_single((root, cache), "license-go", "LICENSE-LOGO is UNKNOWN")

        with tempfile.TemporaryDirectory() as tmp:
            root, cache = clean_root(tmp)
            write(root / "go.mod", "module example.com/f\n\nrequire modernc.org/memory v1.12.1\n")
            write(cache / "modernc.org" / "memory@v1.12.1" / "LICENSE-LOGO", MEMORY_LOGO_NOTICE)
            self.assert_single((root, cache), "license-go", "has no license file")

        with tempfile.TemporaryDirectory() as tmp:
            root, cache = clean_root(tmp)
            write(root / "go.mod", "module example.com/f\n\nrequire example.com/other v1.0.0\n")
            write(cache / "example.com" / "other@v1.0.0" / "LICENSE", BSD3_TEXT)
            write(cache / "example.com" / "other@v1.0.0" / "LICENSE-LOGO", MEMORY_LOGO_NOTICE)
            self.assert_single((root, cache), "license-go", "LICENSE-LOGO is UNKNOWN")


if __name__ == "__main__":
    unittest.main()
