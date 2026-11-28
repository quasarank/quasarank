# Quasarank Lite

Local-first, single-binary SEO and GEO workbench for B2B SaaS (MIT open-source edition). Built with Go, CLI, MCP server, embedded React UI, and PostgreSQL 16.

Quasarank Lite is SEO-first: traditional organic search is the foundation, with generative engine optimization (GEO) layered on top. It targets lean founders, product and growth marketers, and SEO operators at growth-stage B2B SaaS companies (vertical SaaS, DevTools, security/compliance, workflow, and AI-native B2B SaaS) and B2B SaaS agencies.

Quasarank Cloud (managed platform): [https://quasarank.com/](https://quasarank.com/) · Documentation & Deployment Guide: [https://quasarank.com/docs](https://quasarank.com/docs)

## Quickstart: Configure & Start

Download the archive for your platform from [GitHub Releases](https://github.com/quasarank/quasarank/releases) and put `quasarank` on your `PATH`.

1. Start PostgreSQL 16+ bound to loopback (or point at your own):

   ```bash
   docker run -d --name quasarank-postgres -p 127.0.0.1:7813:5432 \
     -e POSTGRES_USER=quasarank -e POSTGRES_PASSWORD='<choose-a-password>' \
     -e POSTGRES_DB=quasarank postgres:16-alpine
   ```

2. Create the configuration file:

   ```bash
   quasarank config init   # writes the .env file (mode 0600) and prints its path
   ```

3. Set the database URL in that file (`~/.config/quasarank/.env` on Linux):

   ```bash
   QUASARANK_DATABASE_URL=postgres://quasarank:<choose-a-password>@127.0.0.1:7813/quasarank?sslmode=disable
   ```

4. Start the local web UI (database migrations run on startup):

   ```bash
   quasarank web   # serves http://127.0.0.1:7810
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

- **Quasarank Lite (this repository, MIT):** Local technical site audits (30+ rules, Lighthouse sampling), CLI/CI workflows, local web UI, and MCP tools on your own PostgreSQL database.
- **Quasarank Cloud ([https://quasarank.com/](https://quasarank.com/)):** Managed cloud edition adding daily AI visibility tracking across ChatGPT, Gemini, and Google AI Overviews, Search Console and GA4 integrations, CMS publishing, team workspaces, and 14-day impact measurement. Compare editions at [https://quasarank.com/docs](https://quasarank.com/docs).

## Contributing, security and license

- Contributing: issues first, curated pull requests welcome. See [.github/CONTRIBUTING.md](.github/CONTRIBUTING.md).
- Security: report vulnerabilities as described in [SECURITY.md](SECURITY.md).
- License: MIT, see [LICENSE](LICENSE).
- Third-party attribution: [NOTICE](NOTICE) and [plugins/NOTICE](plugins/NOTICE).
- Release history: [CHANGELOG.md](CHANGELOG.md).
