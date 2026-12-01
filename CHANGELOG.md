# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.1] - 2026-12-01

### Added

- Pure-Go SQLite default storage backend in WAL mode with zero-Docker startup and dual-backend schema parity against opt-in PostgreSQL 16 (migrations `00001` through `00007`).
- External provider gateway and persistent USD spend ledger (`00004_spend_ledger.sql`) supporting DataForSEO, OpenRouter, PageSpeed Insights, and TreG with per-call and daily budget guardrails, plus `quasarank external` and `quasarank budget` CLI commands.
- Website research and keywords suite (`00005_saved_keywords_and_metrics.sql`): automated site context extraction, keyword discovery, search metrics, keyword clustering, saved keyword workflows, `quasarank keywords` and `quasarank serp` CLI commands, MCP tools, and embedded web views.
- Backlinks intelligence (`00006_backlink_snapshots.sql`): backlink overview, profile inspection, and historical snapshots across CLI (`quasarank backlinks`), MCP tools, and the embedded web UI.
- Domain intelligence and SERP competitor analysis across CLI (`quasarank domain`), MCP tools, and the embedded web UI.
- AI visibility (GEO) tracking core and prompt research explorer (`00007_ai_visibility.sql`): multi-model visibility trackers, scheduled runs, answer and source inspection, trends, exports, and ad-hoc `explore_prompt` across CLI (`quasarank aivis`), MCP tools, and the embedded web UI.
- Seven new SEO and GEO agent skills (`keyword-research`, `keyword-clustering`, `competitive-landscape`, `competitor-analysis`, `link-prospecting`, `ai-prompt-research`, and `ai-visibility-audit`), expanding the bundled plugin suite from 3 to 10 skills.

### Changed

- `README.md` now identifies the open-source edition as `Quasarank Lite` and clarifies the boundary with the managed `Quasarank Cloud` platform.
- Synchronized Claude Code, Codex, and Cursor plugin manifests and embedded web package version metadata to `0.1.1`.

### Fixed

- Return HTTP `405 METHOD_NOT_ALLOWED` instead of `404 NOT_FOUND` for unsupported HTTP methods on registered `/api/v1/*` and `/.well-known/*` routes.

## [0.1.0] - 2026-11-28

Initial open-source release under the MIT License.

### Added

- Project and context workspace for B2B SaaS SEO and GEO work.
- SSRF-hardened web scraper (all outbound traffic goes through a single guarded network layer).
- Technical site audit engine: robots.txt and sitemap discovery, crawl, 30+ SEO rules, template-sampled Lighthouse runs, encrypted per-host cookie credentials, and RFC 9421 Web Bot Auth request signing.
- Local loopback web UI (`Quasarank Lite`) embedded in the binary.
- Command-line interface (`quasarank`).
- Model Context Protocol (MCP) server over `--stdio` and Streamable HTTP, with RFC 6750 Bearer authentication.
- Claude Code, Codex and Cursor plugin manifests with three skills: `seo-audit`, `seo-project-setup` and `seo-coach`.
- Six configurable placeholder API swap slots, each switchable between `local`, `stub` and `remote_api`.
- Optional bring-your-own-key external providers with single-call and daily USD budget guardrails.
