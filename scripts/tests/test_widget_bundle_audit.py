import contextlib
import io
import tempfile
import unittest
from pathlib import Path

from _load import load_script

audit = load_script("widget-bundle-audit")

CLEAN_HTML = """<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <title>Quasarank Widget</title>
    <style>body{margin:0}.a{background:url(data:image/png;base64,AAAA)}</style>
  </head>
  <body>
    <div id="widget-root"></div>
    <script type="module">fetch("/e/abc/data?action=rank_overview");const x=1;</script>
  </body>
</html>
"""

PLACEHOLDER_HTML = """<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <title>Quasarank Widget</title>
  </head>
  <body>
    <div id="widget-root"></div>
    <script type="module"></script>
  </body>
</html>
"""


def wrap(fragment: str) -> str:
    return "<!doctype html>\n<html><head></head><body>\n" + fragment + "\n</body></html>\n"


class FindExternalUrlsTest(unittest.TestCase):
    def test_clean_html_has_no_findings(self):
        self.assertEqual(audit.find_external_urls(CLEAN_HTML), [])

    def test_placeholder_has_no_findings(self):
        self.assertEqual(audit.find_external_urls(PLACEHOLDER_HTML), [])

    def test_each_loading_context_is_one_finding(self):
        cases = {
            "script src": ('<script src="https://cdn.example/x.js"></script>', "https://cdn.example/x.js"),
            "link href": ('<link rel="stylesheet" href="http://x.example/a.css">', "http://x.example/a.css"),
            "css import": ("<style>@import url(https://fonts.example/a.css);</style>", "https://fonts.example/a.css"),
            "fetch": ('<script type="module">fetch("https://api.example/v")</script>', "https://api.example/v"),
            "websocket": ('<script type="module">new WebSocket("wss://x.example")</script>', "wss://x.example"),
        }
        for name, (fragment, url) in cases.items():
            with self.subTest(name):
                findings = audit.find_external_urls(wrap(fragment))
                self.assertEqual(len(findings), 1, findings)
                line, _context, found = findings[0]
                self.assertEqual(found, url)
                self.assertEqual(line, 3)

    def test_inert_urls_are_allowed(self):
        cases = {
            "react error decoder": '<script type="module">var m="https://react.dev/errors/"+e;</script>',
            "svg namespace": '<script type="module">document.createElementNS("http://www.w3.org/2000/svg","svg")</script>',
        }
        for name, fragment in cases.items():
            with self.subTest(name):
                self.assertEqual(audit.find_external_urls(wrap(fragment)), [])

    def test_finding_reports_line_number_and_context(self):
        html = "line one\nline two\n<img src='https://img.example/p.png'>\n"
        self.assertEqual(
            audit.find_external_urls(html),
            [(3, "src=", "https://img.example/p.png")],
        )


class CliTest(unittest.TestCase):
    def run_cli(self, text: str):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "index.html"
            path.write_text(text, encoding="utf-8")
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = audit.main([str(path)])
            return code, out.getvalue()

    def test_clean_file_exits_zero_silently(self):
        code, out = self.run_cli(CLEAN_HTML)
        self.assertEqual(code, 0)
        self.assertEqual(out, "")

    def test_placeholder_exits_zero(self):
        code, _ = self.run_cli(PLACEHOLDER_HTML)
        self.assertEqual(code, 0)

    def test_dirty_file_exits_one_and_prints_each_finding(self):
        code, out = self.run_cli(wrap('<script src="https://cdn.example/x.js"></script>'))
        self.assertEqual(code, 1)
        self.assertIn("https://cdn.example/x.js", out)
        self.assertIn(":3:", out)


if __name__ == "__main__":
    unittest.main()
