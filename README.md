# Quasarank Lite

Local-first, single-binary SEO and GEO workbench (MIT open-source edition) — built to help your site rank everywhere search happens. Built with Go, CLI, MCP server, embedded React UI, and SQLite (default) or PostgreSQL 16.

Quasarank Lite is SEO-first: traditional organic search is the foundation, with generative engine optimization (GEO) layered on top. It is built for technical SEO specialists, developers, and growth teams, in-house or at agencies that manage several client sites, on websites in any industry. Technical site audits (indexability, thin and duplicate content, orphan pages) and keyword cannibalization checks sit alongside keyword research, rank tracking, and AI visibility, all driven from the CLI, MCP clients, or the embedded UI.

Quasarank Cloud (managed platform): [https://quasarank.com/](https://quasarank.com/) · Documentation & Deployment Guide: [https://quasarank.com/docs](https://quasarank.com/docs)

| Resource | Link |
| :--- | :--- |
| MCP integration | [MCP server setup for Claude Code & Cursor](https://quasarank.com/docs/mcp-and-agents) |
| Audit reference | [Site audit rules reference (46 hosted / 33 Lite)](https://quasarank.com/docs/site-audit-rules) |
| Hosted check | [Free 10-page 46-rule SEO & GEO audit + AI visibility check](https://quasarank.com/audit) |

## Quickstart: Start in One Command

Download the archive for your platform from [GitHub Releases](https://github.com/quasarank/quasarank/releases) and put `quasarank` on your `PATH`.

1. Start the local web UI (no Docker or external database needed; creates a local SQLite database and runs migrations automatically):

   ```bash
   quasarank web   # serves http://127.0.0.1:7810
   ```

2. Optional — create the configuration file (`~/.config/quasarank/.env` on Linux) with mode `0600` for provider API keys or to opt into PostgreSQL 16:

   ```bash
   quasarank config init
   ```

   To use PostgreSQL 16 instead of the default SQLite file, set `QUASARANK_DATABASE_URL` in that file:

   ```bash
   QUASARANK_DATABASE_URL=postgres://quasarank:<choose-a-password>@127.0.0.1:7813/quasarank?sslmode=disable
   ```

For binary checksum verification, Docker/source builds, full `.env` reference, CLI flags, and troubleshooting, read the official documentation: [https://quasarank.com/docs](https://quasarank.com/docs)

## MCP (stdio)

Add Quasarank Lite to any MCP client (the same server as `plugins/.mcp.json`):

```json
{
  "mcpServers": {
    "quasarank": {
      "command": "quasarank", "args": ["mcp", "--stdio"]
    }
  }
}
```

For HTTP Bearer token auth, Claude Code / Cursor / Codex plugins, 30+ audit rules, and provider slots, see [https://quasarank.com/docs](https://quasarank.com/docs).

## Quasarank Lite and Quasarank Cloud

- **Quasarank Lite (this repository, MIT):** Local technical site audits (30+ rules, Lighthouse sampling), CLI/CI workflows, local web UI, and MCP tools on local SQLite (default) or your own PostgreSQL 16 database.
- **Quasarank Cloud ([https://quasarank.com/](https://quasarank.com/)):** Managed cloud edition adding daily AI visibility tracking across ChatGPT, Gemini, and Google AI Overviews, Search Console and GA4 integrations, CMS publishing, team workspaces, and 14-day impact measurement. Compare editions at [https://quasarank.com/docs](https://quasarank.com/docs).

## Contributing, security and license

- Contributing: issues first, curated pull requests welcome. See [.github/CONTRIBUTING.md](.github/CONTRIBUTING.md).
- Security: report vulnerabilities as described in [SECURITY.md](SECURITY.md).
- License: MIT, see [LICENSE](LICENSE).
- Third-party attribution: [NOTICE](NOTICE) and [plugins/NOTICE](plugins/NOTICE).
- Release history: [CHANGELOG.md](CHANGELOG.md).
