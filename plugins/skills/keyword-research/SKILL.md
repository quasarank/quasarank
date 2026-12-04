---
name: keyword-research
description: "Research, size, and shortlist keyword opportunities using Quasarank keyword metrics, live SERP checks, and optional sub-country locations, then deliver up to three page-level moves and save confirmed picks."
---

# Quasarank Keyword Research

## Goal

Turn an offering's positioning and buyer problems into a disciplined, evidence-backed keyword shortlist and page plan. Explore broadly across buyer stages, deduplicate close variants so demand is never double-counted, verify live SERP competitiveness, and recommend at most three concrete page-level moves — never one isolated keyword per move.

Use this skill when a team wants to discover what their buyers search for, size demand across new product or service categories or use cases, validate comparison or integration topics, or build a prioritized backlog of target pages.

## Project context

- Resolve the project first with `list_projects`. Match the user's domain; if several could match, ask which one. If none exists, offer `create_project` before running paid research.
- Call `get_project_context` before expanding seeds. Read `business_overview`, `current_goal`, `positioning`, `competitors`, `keyPages`, and `researchLog`. If `business_overview` is empty, ask two brief clarifying questions about the product, ideal customer profile, and target market, confirm the summary, and save it with `update_project_context` (`{ section: "business_overview", content }`); suggest `seo-project-setup` at the end rather than running a full intake here.
- Check `researchLog` for keyword research completed within the last 30 days. Reuse recent findings and already saved terms rather than buying duplicate queries.
- Call `list_saved_keywords` (free) to see what keywords and tags are already tracked in the project, and call `get_suggested_keywords` (free) to pull short seed ideas derived from project topics and any connected Search Console data.
- On finish, persist only confirmed decisions:
  - save and tag the approved keyword shortlist with `save_keywords`;
  - add confirmed new or prioritized target pages with `update_project_context` (`{ addKeyPages }`, each row with `url`, `role` of `hub`, `spoke`, `money`, or `other`, and optional `topic`);
  - log the paid research in one line with `update_project_context` (`{ appendResearchLog: { summary } }`), naming the seeds, market, and top verdict.

## Quasarank MCP tools

- `list_projects`: resolve the `projectId` and default market (`locationCode`, `languageCode`). Uses no credits.
- `get_project_context`, `update_project_context`: read shared project memory and write back confirmed `addKeyPages` and `appendResearchLog` updates. Uses no credits.
- `list_saved_keywords`: inspect existing saved keywords, cached metrics (`searchVolume`, `keywordDifficulty`, `cpc`, `competition`, `intent`), and tags. Uses no credits.
- `get_suggested_keywords`: pull up to 10 short seed ideas from project topics and any connected Search Console data. Uses no credits.
- `get_search_console_performance`: read the queries the site already earns impressions for from its bound Google Search Console site, with clicks, CTR, and average position (for example `dimensions: ["query"]`, `minPosition: 4`, `maxPosition: 20`, `minImpressions: 50`). Read-only and free; when it answers `connectionRequired: true`, continue without it and mention the `connectUrl`.
- `search_serp_locations`: free 30-day cached lookup of sub-country cities, counties, regions, or DMAs by `query` and 2-letter `countryCode`. Returns exact `locationName` values ready for `research_keywords`, `get_keyword_metrics`, and `get_serp_results`. Uses no credits.
- `research_keywords`: expand 1 to 5 `seeds` per call (supports word-bounded `*` wildcards on DataForSEO Labs markets, `resultLimit` of 150, 300, or 500, optional `groupKeywords`, `includeClickstreamData`, and per-seed `locationCode`, `languageCode`, or `locationName`). Paid call with 24-hour local cache and USD budget guardrails; pass `estimateOnly: true` or `maxCostUsd` when checking spend.
- `get_keyword_metrics`: measure `searchVolume`, `keywordDifficulty` (KD, 0 to 100 estimate of ranking difficulty), `cpc` (cost per click, a proxy for commercial buyer value), `competition`, `intent`, and 12-month trends (`includeMonthlyTrends`) for 1 to 700 candidate keywords (each 1 to 80 characters). Paid call with `estimateOnly: true` and `maxCostUsd` controls.
- `get_ranked_keywords`: list the keywords a domain (the project's own or a rival's) already ranks for in one market, with `rank`, `searchVolume`, `keywordDifficulty`, `cpc`, and `trafficEstimate` (for example `maxRank: 20` to surface striking-distance terms, or `excludeBrandTerms` to drop navigational queries). Paid call with 12-hour cache; page with `limit` and `offset`.
- `get_serp_results`: fetch live Google organic listings and SERP features (AI overviews, featured snippets, People Also Ask) for 1 to 10 `queries` per call — each item in `queries` takes `keyword` plus optional `device`, `locationCode`, `locationName`, and `languageCode`, while `depth` (10 to 100 in steps of 10) and `finalUrls` are top-level arguments. Paid call with 12-hour cache and per-query fault isolation.
- `save_keywords`: persist 1 to 100 approved keywords into the project with optional `tags`, `tagMode` (`append` or `replace`), and national `metrics`. Omit `metrics` when saving keywords researched with a sub-country `locationName` so national cached metrics are never overwritten with regional figures. Uses no credits.

## Workflow

1. **Orient and audit existing inventory.** Call `list_projects`, `get_project_context`, `list_saved_keywords`, and `get_suggested_keywords`. When Search Console is connected, call `get_search_console_performance` for striking-distance queries (average position 4 to 20 with real impressions): they are the cheapest wins and strong seeds. Confirm the target country/language (`locationCode`, `languageCode`), buyer persona, and whether any sub-country enterprise hub matters.
2. **Resolve optional sub-country locations.** Only when the user explicitly targets a regional business hub (for example, enterprise financial services in London or New York), call `search_serp_locations` with `query` and `countryCode` to get the exact `locationName`. Otherwise stay at the national country market.
3. **Build and expand seed sets.** Draft 3 to 5 distinct seed angles anchored in `positioning` and buyer intent: core category terms, problem or use-case queries, competitor-alternative or comparison terms, compatibility or integration terms, and compliance or specification terms. If spend sensitivity is unclear, run `research_keywords` with `estimateOnly: true` first, then run the approved seeds (prefer `groupKeywords: true` when exploring broad head terms to surface cleaner themes).
4. **Size and filter candidates.** When you also have user-supplied terms or competitor/persona phrases not yet measured, batch them into `get_keyword_metrics` (up to 700 terms, max 80 characters each). Drop consumer, job-seeker, academic, and out-of-ICP queries. Keep terms with clear commercial, comparison, or high-relevance informational value even when raw `searchVolume` is modest (a 90-search/month query with high `cpc` and clear buying intent often outperforms a 5,000-search/month broad definition query).
5. **Group close variants into page topics.** Merge plurals, word-order variations, and tight synonyms into one topic row and count demand once (use the head term's volume or the deduplicated cluster estimate, never naive sums of overlapping variants). Match each topic against existing `keyPages` to see whether to optimize an existing page or build a new one.
6. **Verify live SERP winnability.** Pick the top 4 to 8 candidate topics and call `get_serp_results` on their primary queries. Inspect who actually ranks in the top 10 (direct products or services, documentation pages, review aggregators, or heavyweight publishers), which page format wins (product landing page, comparison page, technical guide, interactive tool), and whether AI overviews or featured snippets compress clicks. Eliminate topics whose live SERP mismatches the page we can credibly ship.
7. **Select up to three page-level moves.** Rank candidate pages by buyer intent, SERP winnability, alignment with `current_goal`, and effort. Each move must map to one concrete page (new or existing) covering its full variant set.
8. **Deliver the report and confirm writes.** Present the structured Markdown report directly in the conversation. Before calling `save_keywords` or `update_project_context`, ask the user to confirm the shortlisted keywords, tag names, and any `addKeyPages` entries. Once confirmed, call `save_keywords` (omitting `metrics` for any sub-country localized run) and append the summary via `update_project_context` (`{ appendResearchLog: { summary } }`). Suggest `keyword-clustering` next if the user has a large multi-page backlog to map cleanly. When the user wants to keep, revisit, or share the plan, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence stating the single best page-level keyword move and the primary metric + SERP evidence behind it.
2. **The moves**: 1 to 3 numbered page-level moves in priority order. Never assign one isolated keyword per move. Structure every move with these exact labels:
   - **Facts**: primary keyword plus key close variants, deduplicated monthly `searchVolume`, `keywordDifficulty`, `cpc`, `intent`, and what the live SERP shows (incumbent page types, weakest ranker in the top 10, SERP features).
   - **Do this**: concrete steps for one page — existing URL to upgrade or proposed URL path and `role` (`money`, `hub`, `spoke`), page format, primary angle, and the buyer proof or product detail it must include.
   - **Why**: one or two lines tying this page to qualified pipeline, demos, signups, or GEO citation visibility for this business.
3. **Supporting data table**: a Markdown table listing the shortlisted topics and notable deferred candidates, with `pick` rows marked first so the chosen targets stand out immediately:

| Status | Topic / Primary Keyword | Variants Included | Volume | KD | CPC | Intent | SERP Format & Winnability | Target Page |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |

Mark chosen rows with `pick` in the `Status` column and place all `pick` rows at the top of the table; mark deferred rows with `defer` and note briefly why they were held back.
4. **How this report was made**: project name and domain, market (`locationCode`, `languageCode`, and any `locationName`), tools called, seed terms expanded, whether cached results or Clickstream data were used, research date, and any blind spots (for example, unmeasured zero-volume long-tail buyer questions or unverified conversion rates).

## Guardrails

- Never double-count search volume across close variants or recommend separate pages for synonymous phrasings.
- Gloss technical metrics the first time they appear (for example, "KD 34 (keyword difficulty, 0 to 100)", "CPC $18 (cost per click paid in search ads)").
- Never guess search volumes, KD, or SERP rankings from memory; every figure must come from Quasarank tool output or be marked unknown.
- Respect paid spend guardrails: keep seeds focused, preview cost with `estimateOnly: true` when unsure, and check `researchLog` before repeating paid calls.
- When saving keywords researched with a sub-country `locationName`, omit `metrics` in `save_keywords` so national cached metrics stay accurate.
- Confirm keyword picks, tags, and context updates with the user before writing to `save_keywords` or `update_project_context`.
- Write in a calm, evidence-first voice tailored to the user's team. Skip filler, hype, and consumer-marketing advice.
