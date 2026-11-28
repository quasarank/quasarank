# Security policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub Private Vulnerability Reporting: <https://github.com/quasarank/quasarank/security/advisories/new>.

Do not open a public issue, discussion or pull request for a security problem.

## Scope

In scope:

- The Go backend and the `quasarank` command-line interface.
- The MCP server, over both `--stdio` and HTTP.
- The `netguard` server-side request forgery (SSRF) protections.
- The loopback Host and Origin guards.
- The bootstrap token and session cookie.
- AES-GCM encryption of stored per-host crawler credentials.
- The embedded React web UI and the plugin manifests.

Out of scope:

- Third-party providers that Quasarank can call (DataForSEO, Google, OpenRouter, Treg, Context and others). Report those to the vendor.
- Deployments where you expose `127.0.0.1` services to the public internet without an authenticating reverse proxy.
- Denial of service, load testing, and reports that only point out a missing rate limit.

## What to include

- The affected route, CLI command, MCP tool or file.
- The Quasarank version (`quasarank version`), operating system, Go version and PostgreSQL version.
- Exact steps or requests to reproduce.
- What you were able to read, change or spend.

## What to expect

- We acknowledge reports within a few business days.
- We fix confirmed issues and credit you in the fix unless you ask us not to.
- There is no bug bounty program.

## Safe harbor

We will not take action against good-faith research that stays within this policy. That means:

- Use only systems, accounts and data you own.
- Do not spend provider credits you did not pay for.
- Do not access or modify other people's data.
