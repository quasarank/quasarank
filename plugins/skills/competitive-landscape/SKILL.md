---
name: competitive-landscape
description: "Discover and benchmark SERP competitors across organic footprint, keyword themes, and backlink authority, then surface two to three highest-winnability moves and confirm rivals in project context."
---

# Quasarank Competitive Landscape

## Goal

Map who actually wins organic search attention in a category, separate real product competitors from directories and publishers, benchmark each rival's traffic and backlink authority against the project's own baseline, and pinpoint two to three high-winnability openings verified on live SERPs.

Use this skill when a team wants a market-level view of organic search competition, needs to discover SERP rivals they have overlooked, or wants to decide where a smaller or mid-stage domain can beat larger incumbents first.

## Project context

- Resolve the project with `list_projects` and read its shared memory with `get_project_context` (`business_overview`, `current_goal`, `positioning`, stored `competitors`, `keyPages`, and `researchLog`).
- Check `researchLog` for competitive landscape or domain intelligence runs within the last 30 days. Reuse recent findings and explain what is already cached before making new paid calls.
- Confirm the project's primary `domain` and default market (`locationCode`, `languageCode`). Note that DataForSEO Labs tools (`find_serp_competitors`, `get_domain_overview`, `get_domain_keyword_suggestions`) cover 94 supported countries; if the project market is outside that set, confirm the fallback market (such as US `2840`) before proceeding.
- On finish, write back confirmed updates via `update_project_context`:
  - add newly confirmed direct rivals with `{ addCompetitors }` (one domain per row with concise `notes` explaining their segment);
  - record a one-line summary with `{ appendResearchLog: { summary } }`.

## Quasarank MCP tools

- `list_projects`: resolve `projectId`, domain, and default market. Uses no credits.
- `get_project_context`, `update_project_context`: read shared memory and save confirmed `addCompetitors` and `appendResearchLog` entries. Uses no credits.
- `research_keywords`: optional expansion of 1 to 5 category seeds when no seed keyword set exists for competitor discovery. Paid call with 24-hour cache and `estimateOnly: true` / `maxCostUsd` controls.
- `find_serp_competitors`: discover competing domains ranking across 1 to 100 target `keywords`, returning `domain`, `keywordsCount`, `avgPosition`, `medianPosition`, `visibility`, `etv` (estimated monthly organic traffic value), and `relevantSerpItems`. Pass `excludeDomains` containing the project's own domain, `resultTypes` such as `["organic", "featured_snippet"]`, and `sortBy` (`visibility`, `traffic_estimate`, `avg_position`, or `keyword_count`). Paid call with 12-hour cache.
- `get_domain_overview`: compare estimated `organicTraffic` and `organicKeywords` for the project domain and each shortlisted rival (`scope`: `subdomains`, `domain`, `subfolder`, or `exact_url`; note that narrow scopes return `domainWide: true` because totals reflect the full domain). Paid call with 12-hour cache.
- `get_domain_keyword_suggestions`: pull up to 100 top traffic-driving organic keywords per domain (`keyword`, `rank`, `relativeUrl`, `searchVolume`, `keywordDifficulty`, `cpc`, `intent`, `traffic`) to see which themes and page families drive each rival's visibility. Paid call with 12-hour cache.
- `get_ranked_keywords`: list the keywords each shortlisted rival ranks for in the project market (`resultTypes` such as `["organic", "featured_snippet"]`, `sortBy: "traffic_estimate"`, optional `maxRank`), returning `rank`, `searchVolume`, `trafficEstimate`, and `relativeUrl` to map where category visibility is concentrated. Paid call with 12-hour cache; page with `limit` and `offset`.
- `get_backlinks_overview`: compare authority baselines (`rank`, `referringDomains`, `backlinks`, `brokenBacklinks`, `spamScore`, and 12-month growth trends, with `hideSpam: true` by default) for the project and shortlisted rivals. Paid call with 6-hour cache.
- `get_keyword_metrics`: measure `searchVolume`, `keywordDifficulty`, `cpc`, and `intent` across candidate opening keywords (up to 700 terms per call; supports `estimateOnly: true` and `maxCostUsd`). Paid call.
- `get_serp_results`: verify live Google top-10 results and SERP features for 1 to 10 priority opening `queries` to confirm that lower-authority or thin pages are actually beatable. Paid call with 12-hour cache.
- `get_search_console_performance`: read the project's own first-party Google Search Console queries, clicks, impressions, and average positions (for example `dimensions: ["query"]`, `rowLimit: 100`) to ground the category query set and the project's side of the benchmark in real data. Read-only and free; when it answers `connectionRequired: true`, continue with modeled estimates and mention the `connectUrl`.

## Workflow

1. **Orient and establish the category query set.** Call `list_projects` and `get_project_context`. Assemble 10 to 30 non-branded keywords representing the product category, top buyer workflows, and comparison intent (from `keyPages`, saved context, user input, non-branded queries already earning impressions in `get_search_console_performance` when Search Console is connected, or a focused `research_keywords` call if needed).
2. **Discover and classify SERP competitors.** Call `find_serp_competitors` across those keywords with the project's own domain in `excludeDomains` and `resultTypes: ["organic", "featured_snippet"]`. Group the returned domains into:
   - **Direct rivals** (competing products or services targeting the same buying committee);
   - **Adjacent or enterprise suite rivals** (broader platforms overlapping one workflow);
   - **Non-competitor SERP incumbents** (software review directories, analyst sites, media publishers, or documentation aggregators — keep note of their SERP share, but do not confuse them with product rivals).
   Select 3 to 5 direct/adjacent rivals (combining stored `competitors` with the strongest newly discovered SERP rivals) for benchmarking.
3. **Benchmark organic footprint and authority.** For the project domain and each of the 3 to 5 shortlisted rivals, call `get_domain_overview` and `get_backlinks_overview`. Compare `organicTraffic`, `organicKeywords`, authority `rank`, `referringDomains`, and 12-month backlink trend to quantify the real authority gap. Call out `domainWide: true` whenever inspecting a narrower path or subdomain.
4. **Extract winning keyword themes and page patterns.** Call `get_domain_keyword_suggestions` on the 2 to 4 rivals closest in stage or most visible on commercial terms. Look for repeatable growth engines: comparison hubs (`/compare/...`), integration directories (`/integrations/...`), template or calculator libraries, compliance/security hubs, or high-intent use-case pages.
5. **Spot and verify winnable openings.** Shortlist 4 to 8 high-intent topics where rivals capture meaningful traffic yet authority requirements look realistic. Run `get_keyword_metrics` to confirm `searchVolume`, `keywordDifficulty`, and `cpc` on any unmeasured gaps, then run `get_serp_results` on the top candidate queries to verify live top-10 weaknesses (outdated articles, generic directories, weak intent match, or peer-authority domains ranking on page one).
6. **Choose two to three highest-winnability moves.** Prioritize openings where our product positioning gives a clear editorial edge and the live SERP shows achievable authority requirements — avoid telling an early-stage domain to attack KD 85 category head terms first.
7. **Deliver the report and confirm context write-back.** Present the complete Markdown report directly in the conversation. Ask the user to confirm any newly discovered rivals before saving them via `update_project_context` (`{ addCompetitors }`), and record the run via `{ appendResearchLog: { summary } }`. Suggest `competitor-analysis` next to dissect the single most important rival in depth, or `keyword-research` to size the winning theme. When the user wants to keep, revisit, or share the landscape, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence summarizing where the project stands in the landscape and naming the single highest-winnability opening with its key metric evidence.
2. **The moves**: 2 to 3 numbered strategic moves in priority order (use 1 only when data reveals a single clear opening). Structure each move with these exact labels:
   - **Facts**: target topic or page family, which rivals win it today (with their `organicTraffic`, `referringDomains`, or `rank`), verified `searchVolume`, `keywordDifficulty`, and what `get_serp_results` showed about top-10 weaknesses.
   - **Do this**: specific page family or hub to build or upgrade, differentiated product proof to include, and concrete initial pages to ship first.
   - **Why**: one or two lines explaining why this opening is winnable given our current authority gap and how it captures qualified demand.
3. **Supporting data tables**: include two concise Markdown tables with `pick` rows marked first:

**Landscape benchmark table** (put our project row and `pick` benchmark rivals at the top):

| Status | Domain | Type | Organic Traffic | Organic Keywords | Authority Rank | Referring Domains | Primary Growth Engine |
| --- | --- | --- | --- | --- | --- | --- | --- |

**Winnable openings table** (put `pick` rows first, followed by `defer` rows with why they wait):

| Status | Opening Theme / Query | Leading Rival | Volume | KD | Live SERP Signal | Recommended Play |
| --- | --- | --- | --- | --- | --- | --- |

4. **How this report was made**: project name and domain, market (`locationCode`, `languageCode`), seed keyword count passed to `find_serp_competitors`, domains benchmarked, tools called, cache or scope notes (including any `domainWide: true` caveat), research date, and limitations (such as DataForSEO ETV being modeled estimates rather than actual analytics traffic).

## Guardrails

- Always distinguish modeled traffic estimates (`organicTraffic`, `etv`) from actual first-party analytics traffic.
- Separate direct rivals from directories, review marketplaces, and media publishers before recommending additions to `competitors`.
- Gloss metrics on first mention (for example, "ETV (estimated monthly organic traffic value)", "referring domains (distinct websites linking to a domain)", "KD (keyword difficulty, 0 to 100)").
- Keep paid calls disciplined: benchmark 3 to 5 key rivals rather than pulling full domain and backlink profiles for 20 low-relevance domains.
- Never invent traffic numbers, domain authority scores, or competitor weaknesses not observed in tool responses.
- Confirm rival additions before writing `{ addCompetitors }` to `update_project_context`.
- Write plainly and analytically for founders and marketing leaders; skip generic SWOT boilerplate.
