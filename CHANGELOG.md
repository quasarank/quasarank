# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- `README.md` now identifies the open-source edition as `Quasarank Lite` and clarifies the boundary with the managed `Quasarank Cloud` platform.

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
