#!/usr/bin/env bash
# Writes the minimal embedded UI placeholders so that a bare checkout compiles
# without a frontend build. No network, no git.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UI_DIR="${UI_DIR:-${REPO}/internal/ui}"

mkdir -p "${UI_DIR}/dist" "${UI_DIR}/widget" "${UI_DIR}/report-widgets"

cat > "${UI_DIR}/dist/index.html" <<'HTML'
<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <title>Quasarank Lite — Open-Source SEO &amp; GEO Workbench</title>
  </head>
  <body>
    <div id="root"></div>
  </body>
</html>
HTML

cat > "${UI_DIR}/widget/index.html" <<'HTML'
<!doctype html>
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
HTML

printf 'var LabReportWidgets = { version: "0.1.0" };\n' > "${UI_DIR}/report-widgets/v1.js"

chmod 0644 "${UI_DIR}/dist/index.html" "${UI_DIR}/widget/index.html" "${UI_DIR}/report-widgets/v1.js"
