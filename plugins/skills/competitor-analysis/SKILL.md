---
name: competitor-analysis
description: "Deep-dive one named competitor's top organic keyword portfolio, page architecture, backlink profile, and live SERP weaknesses to produce up to three evidence-backed counter-moves."
---

# Quasarank Competitor Analysis

## Goal

Dissect a single named competitor's organic search playbook — which pages drive their non-branded traffic, which linkable assets earn their strongest backlinks, and where their rankings are vulnerable on live Google SERPs — and turn those findings into at most three concrete counter-moves tailored to our product positioning.

Use this skill when a team wants to understand why one specific rival outranks them, reverse-engineer a competitor's highest-performing content or comparison engine, or build an actionable plan to overtake them on commercial queries.

## Project context

- Resolve the project with `list_projects` and call `get_project_context` (`business_overview`, `current_goal`, `positioning`, `competitors`, `keyPages`, and `researchLog`).
- Confirm the single competitor domain to analyze. If the user has not named one yet, check stored `competitors` or run `find_serp_competitors` on 5 to 15 priority category keywords (excluding the project domain) and ask the user to choose one rival before running a deep dive.
- Check `researchLog` for any analysis of the same competitor domain within the last 30 days so you build on recent findings instead of repeating paid calls.
- On finish, persist confirmed takeaways via `update_project_context`:
  - upsert the analyzed rival and concise strategy notes with `{ addCompetitors }`;
  - add confirmed counter-pages or comparison pages with `{ addKeyPages }`;
  - log a one-line summary with `{ appendResearchLog: { summary } }`.

## Quasarank MCP tools

- `list_projects`: resolve `projectId`, domain, and default market (`locationCode`, `languageCode`). Uses no credits.
- `get_project_context`, `update_project_context`: read shared memory and write back confirmed `addCompetitors`, `addKeyPages`, and `appendResearchLog` entries. Uses no credits.
- `find_serp_competitors`: optional rival selection when the user has not named a target domain, or to verify keyword overlap on priority terms (`keywords`, `excludeDomains`, `resultTypes`, `sortBy`). Paid call with 12-hour cache.
- `get_domain_overview`: compare estimated `organicTraffic` and `organicKeywords` for the competitor and our project (`scope`: `subdomains`, `domain`, `subfolder`, or `exact_url`; note `domainWide: true` on narrow scopes). Paid call with 12-hour cache.
- `get_domain_keyword_suggestions`: inspect up to 100 top organic keywords driving traffic to the competitor (and optionally a specific subfolder like `rival.example.org/blog` or `rival.example.org/compare` with `scope: "subfolder"`), returning `keyword`, `rank`, `relativeUrl`, `searchVolume`, `keywordDifficulty`, `cpc`, `intent`, and `traffic`. Paid call with 12-hour cache.
- `get_ranked_keywords`: page through the full set of keywords the competitor ranks for (beyond the top 100), with `rank`, `searchVolume`, `trafficEstimate`, `relativeUrl`, and `itemType`; use `excludeBrandTerms` with the competitor's brand names and `maxRank: 10` to isolate the non-branded terms where they win page one. Paid call with 12-hour cache; page with `limit` and `offset`.
- `get_backlinks_overview`: inspect the competitor's authority `rank`, `referringDomains`, `backlinks`, `brokenBacklinks`, `spamScore`, 12-month trends, and top referring domains (`hideSpam: true` default; note `scopeNote` when using `subfolder` scope). Paid call with 6-hour cache.
- `get_backlinks_profile`: inspect paginated individual backlinks pointing to the competitor domain or a key subfolder (`mode: "one_per_domain"`, `hideSpam: true`, `sortField: "domainRank"` or `"rank"`, `sortOrder: "desc"`, and `filters` such as `linkType: "dofollow"`, `hideLost: true`, `hideBroken: true`, `minDomainRank`). Reveals exact `urlFrom`, `urlTo`, `domainFrom`, `domainFromRank`, `spamScore`, and `anchor` text to expose which assets earn links. Paid call with 6-hour cache.
- `get_serp_results`: run live Google SERP checks on 5 to 10 priority head-to-head queries where the competitor ranks to evaluate their title/snippet angle, content depth, SERP features, and direct displacement opportunities. Paid call with 12-hour cache.
- `research_keywords`: optional expansion of 1 to 5 competitor theme seeds (such as comparison or feature-gap terms) when sizing adjacent counter-topics (`estimateOnly: true` / `maxCostUsd` available). Paid call with 24-hour cache.
- `get_search_console_performance`: read our own first-party Google Search Console data for the head-to-head queries (for example `dimensions: ["query", "page"]` with a `query` filter) to see where we already earn impressions and at what average position. Read-only and free; when it answers `connectionRequired: true`, rely on modeled estimates and mention the `connectUrl`.

## Workflow

1. **Orient and baseline both domains.** Call `list_projects` and `get_project_context`. Confirm the single competitor domain (using `find_serp_competitors` only if none is chosen). Call `get_domain_overview` and `get_backlinks_overview` for both the competitor and our project domain (unless our baseline is already in `researchLog` from the last 30 days) so every recommendation reflects the real scale and authority ratio.
2. **Map the competitor's keyword portfolio and traffic pillars.** Call `get_domain_keyword_suggestions` on the competitor's main domain. Separate branded queries from non-branded acquisition queries. Group non-branded keywords by `relativeUrl` and page family (product pages, comparison/alternative pages, integration pages, documentation, glossary/guides, interactive tools or templates). If one subfolder drives outsized traffic, optionally inspect that subfolder with `scope: "subfolder"`.
3. **Audit their linkable assets and authority moat.** Call `get_backlinks_profile` on the competitor with `mode: "one_per_domain"`, `hideSpam: true`, `sortField: "domainRank"`, and `filters: { linkType: "dofollow", hideLost: true, hideBroken: true }` (keeping total filter slots within the server limit of 8, noting `hideSpam` uses 2 slots and `subfolder` uses 4 slots). Tally which `urlTo` destinations collect the highest-authority links — original benchmark reports, free calculators, open docs, partner integration pages, or thought-leadership essays — and note recurring `anchor` patterns. Check Step 1's `get_backlinks_overview` for aggregate `brokenBacklinks` counts, and when inspecting individual broken-link targets in `get_backlinks_profile`, omit `hideBroken: true` (or set `hideBroken: false`) so broken rows (`isBroken`) remain visible.
4. **Probe live SERP weaknesses head-to-head.** Pick 5 to 10 high-value non-branded keywords where the competitor ranks in positions 1 to 10 and our positioning is strong (optionally check adjacent comparison terms with `research_keywords`). Call `get_serp_results` on those queries, and when Search Console is connected, check `get_search_console_performance` for our own impressions and average position on the same queries. Inspect whether the competitor ranks with a generic homepage, a dated blog post, a thin comparison page, or a page lacking clear pricing/technical proof, and check whether featured snippets, People Also Ask, or AI overviews create an entry wedge.
5. **Formulate up to three concrete counter-moves.** Choose 1 to 3 counter-plays with the sharpest return:
   - overtaking a vulnerable high-intent commercial or comparison cluster where the rival's page is weak;
   - replicating and out-executing their best programmatic or mid-funnel page family (for example, integration or workflow pages) with stronger product proof;
   - building a superior linkable asset to close the authority gap where their top referring domains cluster.
6. **Deliver the report and confirm write-back.** Present the complete Markdown report directly in the conversation. Confirm with the user before saving updated competitor notes (`{ addCompetitors }`), target counter-pages (`{ addKeyPages }`), and the one-line log (`{ appendResearchLog: { summary } }`) via `update_project_context`. Suggest `link-prospecting` next if their backlink gap is the main bottleneck, or `keyword-clustering` to map the winning counter-theme into pages. When the user wants to keep, revisit, or share the analysis, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence naming the competitor's real organic advantage and the single highest-leverage counter-move we should execute first.
2. **The moves**: 1 to 3 numbered counter-moves in priority order. Structure each move with these exact labels:
   - **Facts**: competitor's ranking `relativeUrl` and positions, keyword `searchVolume` and `keywordDifficulty`, relevant `get_backlinks_profile` / `referringDomains` evidence, and specific weaknesses observed in `get_serp_results`.
   - **Do this**: the exact counter-page or asset to ship (existing `keyPages` URL to upgrade or proposed URL path and `role`), structural elements that beat the rival's page (interactive proof, architecture diagrams, transparent comparisons, schema/answer structure for GEO), and next execution step.
   - **Why**: one or two lines tying the counter-move to our `positioning`, buyer differentiation, and realistic odds of displacing the rival.
3. **Supporting data table**: a competitor keyword and asset gap table with `pick` rows marked first:

| Status | Topic / Keyword | Rival URL & Rank | Volume | KD | Observed SERP or Link Weakness | Our Counter-Page / Action |
| --- | --- | --- | --- | --- | --- | --- |

Place all `pick` rows first, followed by notable `defer` rows (such as branded competitor terms or high-authority moats that are not worth attacking yet).
4. **How this report was made**: project domain, competitor domain, market (`locationCode`, `languageCode`), scopes inspected (`subdomains`, `subfolder`, or `exact_url`, plus any `domainWide: true` caveat), tools called, backlink filter settings (`hideSpam`, `mode`, `sortField`), research date, and limitations (modeled ETV estimates, top-100 suggestion cap, and uninspected private conversion data).

## Guardrails

- Separate branded traffic from non-branded traffic before praising a competitor's SEO playbook; high branded search volume reflects brand demand, not transferable SEO tactics.
- Never recommend copying a competitor's content verbatim or chasing their branded navigational keywords unless building an honest, differentiated comparison page.
- Stay within `get_backlinks_profile` server-side filter budgets (8 combined slots max: `subfolder` takes 4, `hideSpam` takes 2, leaving 2 user filter fields when both are active).
- Gloss metrics on first use (such as `domainFromRank`, `referringDomains`, `spamScore`, `dofollow`, and `keywordDifficulty`).
- Never fabricate competitor traffic, backlink counts, or page contents not grounded in tool outputs.
- Confirm context writes before calling `update_project_context`.
- Maintain a disciplined, strategic tone — direct, specific, and free of hype.
