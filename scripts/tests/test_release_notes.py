import io
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path

from _load import load_script

SAMPLE = "## [0.2.0] - x\n- b\n## [0.1.0] - y\n- a\n"
HEADER = "Documentation & Deployment Guide: https://" + "quasarank" + ".com/docs"


class ReleaseNotesTest(unittest.TestCase):
    def setUp(self):
        self.mod = load_script("release-notes")

    def run_main(self, argv):
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = self.mod.main(argv)
        return code, out.getvalue(), err.getvalue()

    def test_release_notes_extracts_section(self):
        self.assertEqual(self.mod.extract(SAMPLE, "0.1.0"), "- a")
        self.assertEqual(self.mod.extract(SAMPLE, "0.2.0"), "- b")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "CHANGELOG.md")
            path.write_text(SAMPLE)
            code, out, _ = self.run_main(["v0.1.0", "--changelog", str(path)])
        self.assertEqual(code, 0)
        self.assertEqual(out, HEADER + "\n\n- a\n")

    def test_release_notes_render_pins_docs_header(self):
        self.assertEqual(self.mod.DOCS_HEADER, HEADER)
        self.assertEqual(self.mod.render(SAMPLE, "0.1.0"), HEADER + "\n\n- a")
        self.assertEqual(self.mod.render("## [Unreleased]\n- u\n" + SAMPLE, "0.1.0"), HEADER + "\n\n- a")
        with self.assertRaises(ValueError):
            self.mod.render(SAMPLE, "0.3.0")

    def test_release_notes_rejects_bad_input(self):
        for version in ["0.3.0", "v1.0", "1.0.0-rc1"]:
            with self.assertRaises(ValueError, msg=version):
                self.mod.extract(SAMPLE, version)
        with self.assertRaises(ValueError):
            self.mod.extract("## [0.1.0] - y\n\n## [0.0.9] - z\n- q\n", "0.1.0")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "CHANGELOG.md")
            path.write_text(SAMPLE)
            code, out, err = self.run_main(["v0.3.0", "--changelog", str(path)])
        self.assertEqual(code, 1)
        self.assertEqual(out, "")
        self.assertNotEqual(err, "")


    def test_release_notes_rejects_trailing_newline_version(self):
        for version in ["0.1.0\n", "0.1.0\n\n", " 0.1.0"]:
            with self.assertRaises(ValueError, msg=repr(version)):
                self.mod.extract(SAMPLE, version)
        code, out, err = self.run_main(["v0.1.0\n"])
        self.assertEqual(code, 1)
        self.assertEqual(out, "")
        self.assertIn("is not X.Y.Z", err)

if __name__ == "__main__":
    unittest.main()
