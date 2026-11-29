# Contributing to Quasarank

Thank you for your interest in Quasarank, a local-first SEO and generative engine optimization (GEO) workbench for B2B SaaS teams.

## Policy: issues first, curated pull requests welcome

1. Open an issue before you write code, using the bug or feature form. Describe the problem and the outcome you want.
2. Wait for a maintainer to confirm the direction. Small fixes (typos, clear bugs with a test) may go straight to a pull request.
3. Open a pull request that links the issue. Maintainers review and merge on a best-effort basis, and may decline changes that do not fit the project direction.

Security problems are never filed as public issues or pull requests. Report them privately through GitHub Private Vulnerability Reporting: <https://github.com/quasarank/quasarank/security/advisories/new>. See [SECURITY.md](../SECURITY.md).

## Scope

Quasarank targets growth-stage B2B SaaS teams (vertical SaaS, DevTools, security/compliance, workflow, and AI-native B2B SaaS) and the B2B SaaS agencies that serve them. Contributions for online retail e-commerce integrations or for consumer brick-and-mortar local listings (map grids, business profile reviews) are out of scope and will be declined.

Use "GEO" for generative AI search. Do not add proprietary algorithms; external capabilities belong behind configurable placeholder API slots.

## Local gate

Quasarank defaults at runtime to embedded pure-Go SQLite (`<QUASARANK_DATA_DIR>/quasarank.db`, mode `0600`), so `quasarank web` and CLI commands run without Docker or an external database. Local development and the contributor test gate verify both SQLite and PostgreSQL 16 backends (including `internal/infra/db/schema_parity_test.go` and `TestRepo_DBDriverIsolation`).

Prerequisites, once per checkout:

```bash
npm --prefix ./web ci                  # web lint, typecheck, test and build need node_modules
docker compose up -d && make db-init   # PostgreSQL 16 on 127.0.0.1:7813; writes QUASARANK_DB_PROVIDER=postgres, QUASARANK_DATABASE_URL and QUASARANK_TEST_DATABASE_URL to ./.env.local
```

SQLite tests run against isolated temporary database files (`testutil.NewTempSQLitePath`), while PostgreSQL integration and dual-backend schema parity tests read `QUASARANK_TEST_DATABASE_URL` from the environment, or from `./.env.local`, and refuse any database whose name does not end in `_test`. `make test` itself never loads `.env.local` into the environment. `make lint` runs `scripts/env-align-check.py`, which fails when `.env.local` declares a key that `.env.example` does not, repeats a key, or is not mode `0600`; it reports key names only. Schema changes must ship matching migrations under both `migrations/` and `migrations/sqlite/`.

Run this inside the module root before opening a pull request:

```bash
make lint && make test && CGO_ENABLED=0 make build && make clean-room-check
```

`make clean-room-check` runs `make license-check` first, which calls `go mod download` so that the license scan sees every module in `go.mod`, including platform-only ones; the first run needs network access to the Go module proxy.

`make build` replaces the committed UI placeholders under `internal/ui/` with the real bundle. Run `make restore-ui-placeholders` before you commit, because CI fails when the committed `internal/ui/` files differ from the placeholders.

Tests must not call live vendor APIs or reach non-loopback hosts. Use Go 1.26.5 with `CGO_ENABLED=0`, and keep the web workbench tests green with `npm test` inside `web/`.

## Clean-room rules

- No API keys, secrets, internal host paths or internal URLs in any file.
- No `README.md` files below the module root, and no emoji.
- Do not add dependencies on the disallowed list enforced by `make clean-room-check`.

## License

Quasarank is licensed under the MIT License ([LICENSE](../LICENSE)). By submitting a contribution you agree that it is licensed under the same terms (inbound equals outbound). No separate contributor license agreement is required.
