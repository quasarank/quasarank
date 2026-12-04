---
name: keyword-clustering
description: "Cluster saved or researched keywords strictly by live Google SERP overlap, map each cluster 1:1 to an existing or proposed URL, flag cannibalization risks, and tag confirmed clusters."
---

# Quasarank Keyword Clustering

## Goal

Group a project's keywords into clean, non-overlapping page clusters based on live Google SERP overlap rather than surface word similarity, map every cluster 1:1 to a single target URL, and surface keyword cannibalization risks before content gets written or split across competing pages.

Use this skill when a team already has a saved keyword backlog (or a freshly researched set of 15 to 100 terms) and needs to decide how many pages to create, which keywords belong on the same page, which existing pages to consolidate, and which three page moves to execute first.

## Project context

- Resolve the project with `list_projects`. Match by domain, or offer `create_project` if none exists.
- Call `get_project_context` first to load `business_overview`, `current_goal`, `positioning`, `keyPages`, and `researchLog`. Existing `keyPages` (their `url`, `role`, and `topic`) are essential for 1:1 cluster mapping and cannibalization checks.
- Check `researchLog` for clustering or keyword research within the last 30 days so you reuse existing saved keywords instead of repeating paid discovery.
- Call `list_saved_keywords` (free) to load the project's saved keywords, metrics, and current tags.
- On finish, write back only confirmed changes:
  - apply cluster tags to saved keywords using `save_keywords` (`tags` with `tagMode: "append"` or `"replace"` after user confirmation);
  - upsert confirmed target URLs into `keyPages` via `update_project_context` (`{ addKeyPages }`) and append a one-line summary via `{ appendResearchLog: { summary } }`.

## Quasarank MCP tools

- `list_projects`: resolve `projectId` and default market (`locationCode`, `languageCode`). Uses no credits.
- `get_project_context`, `update_project_context`: read `keyPages` and shared memory; save confirmed `addKeyPages` and `appendResearchLog` updates. Uses no credits.
- `list_saved_keywords`: retrieve up to 500 saved keywords per page with optional `search`, `tags`, `sort`, and `order` filters. Uses no credits.
- `research_keywords`: optional expansion of 1 to 5 seeds when the saved list is empty or missing a core product theme. Paid call with 24-hour local cache and `estimateOnly: true` / `maxCostUsd` budget controls.
- `get_serp_results`: fetch live Google top-10 organic URLs and SERP features for 1 to 10 `queries` per call — each item in `queries` takes `keyword` plus optional `device`, `locationCode`, `locationName`, and `languageCode`, while `depth` (10 to 100 in steps of 10; `depth: 10` is ideal for SERP-overlap clustering) and `finalUrls` are top-level arguments. Paid call with 12-hour cache and per-query fault isolation.
- `get_ranked_keywords`: optional read of the keywords the project domain already ranks for (`rank`, `searchVolume`, `relativeUrl`), so each cluster can be mapped to the page that already holds positions for it. Paid call with 12-hour cache; page with `limit` and `offset`.
- `save_keywords`: persist keywords or apply cluster tags (`tags`, `tagMode: "append"` or `"replace"`) for up to 100 keywords per batch. Uses no credits.
- `get_search_console_performance`: when Search Console is connected, read which of the site's own pages already earn impressions for each query (`dimensions: ["query", "page"]`, with a `query` filter or `rowLimit` up to 1000). Two of the site's pages earning impressions for the same query is first-party cannibalization evidence. Read-only and free; when it answers `connectionRequired: true`, rely on live SERPs alone.

## Workflow

1. **Load the keyword pool and page map.** Call `list_projects`, `get_project_context`, and `list_saved_keywords`. If the user wants to cluster a specific tag or topic slice, filter `list_saved_keywords` with `tags` or `search`. If no saved keywords exist yet, either run a tightly scoped `research_keywords` call (offering `estimateOnly: true` first) or ask the user to paste their list.
2. **Pre-group obvious morphological variants to save SERP spend.** Before calling `get_serp_results`, collapse exact singular/plural pairs and trivial punctuation variants so you only pull live SERPs for distinct candidate phrasings (typically 10 to 30 representative queries, batched up to 10 per `get_serp_results` call). Explain the planned batch count before running larger SERP checks.
3. **Fetch live SERPs and measure URL overlap.** Call `get_serp_results` with top-level `depth: 10` and each query item matching the project's primary market and `device`. Compare the top-10 organic `url` lists pairwise:
   - **Merge into one cluster** when two queries share at least 3 to 4 identical ranking URLs (or clearly share the same dominant page format and buyer intent).
   - **Split into separate clusters** when two queries share 0 to 1 ranking URLs or attract fundamentally different page types (for example, a product landing page vs. an API reference doc or a comparison page), even if the keywords share words.
   - Note any fault-isolated `failed` queries in the batch rather than guessing their overlap.
4. **Assign one primary keyword and deduplicated demand per cluster.** For each cluster, pick the clearest commercial or highest-demand head term as the primary keyword, list the secondary variants absorbed by that page, and record the cluster's dominant search intent (`commercial`, `transactional`, `informational`, or `navigational`) plus winning SERP format.
5. **Map every cluster 1:1 to a target URL and check cannibalization.** Match each cluster against existing `keyPages` and any domain URLs visible in the live SERP results:
   - **Existing match**: assign the single best `keyPages` URL (role `money`, `hub`, `spoke`, or `other`) to optimize.
   - **New page**: propose a clean, descriptive URL path (for example, `/solutions/soc2-automation`, `/compare/rival-name`, or `/guides/enterprise-sso`) with a clear `role`.
   - **Cannibalization flag**: flag any case where two existing site URLs appear for queries in the same cluster, or where two separate `keyPages` claim the same topic. When Search Console is connected, confirm with `get_search_console_performance` (`dimensions: ["query", "page"]`) whether both pages actually split impressions. Recommend one canonical winner and an action (merge and 301 redirect, narrow the secondary page's intent, or re-anchor internal links).
6. **Prioritize up to three page moves.** Choose the 1 to 3 highest-leverage clusters or cannibalization cleanups based on `current_goal`, commercial intent, SERP winnability, and consolidation upside.
7. **Deliver the report and confirm tag/context updates.** Present the complete Markdown report directly in the conversation. Ask the user to confirm the proposed cluster tag names (for example, `cluster:pricing-comparison`, `cluster:sso-hub`) and any new `keyPages` rows before calling `save_keywords` and `update_project_context` (`{ addKeyPages }` and `{ appendResearchLog: { summary } }`). Suggest `seo-audit` if cannibalization or technical indexing blocks exist, or `competitor-analysis` to dissect the top ranker on the lead cluster. When the user wants to keep, revisit, or share the page plan, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence naming the highest-impact cluster move or cannibalization fix and the SERP-overlap evidence behind it.
2. **The moves**: 1 to 3 numbered page or consolidation moves in priority order. Structure each move with these exact labels:
   - **Facts**: cluster name, primary keyword and secondary variants, shared top-10 SERP URL overlap count, combined deduplicated demand (`searchVolume`) and `keywordDifficulty` range, and any cannibalization evidence.
   - **Do this**: exact 1:1 URL assignment (existing page to update/consolidate or new URL path + `role`), required page format matching the live SERP, and concrete on-page or internal-link steps.
   - **Why**: one or two lines explaining why consolidating or building this exact cluster improves rankings, prevents keyword cannibalization, and serves buyer intent.
3. **Supporting data table**: a complete cluster-to-page mapping table with `pick` rows marked first:

| Status | Cluster | Primary Keyword | Secondary Variants | Intent & SERP Format | SERP Overlap Basis | Target URL (1:1) | Action / Cannibalization Risk |
| --- | --- | --- | --- | --- | --- | --- | --- |

Mark the chosen priority clusters with `pick` at the top of the table and remaining clusters with `backlog` or `merge`.
4. **How this report was made**: project name and domain, market (`locationCode`, `languageCode`, `device`), total keywords clustered, number of live SERPs checked with `get_serp_results`, overlap threshold used, any failed or unverified queries, and research date.

## Guardrails

- Cluster by live SERP URL overlap, never by alphabetical grouping or word-stem intuition alone.
- Enforce a strict 1:1 rule: one intent cluster maps to one canonical target URL. Never assign the same cluster to two pages.
- Gloss technical terms on first use (such as "SERP overlap (how many of the same pages rank in Google's top 10 for two queries)" and "keyword cannibalization (multiple pages on the same site competing for the same search intent)").
- Do not fabricate URLs on the user's site as existing pages unless confirmed in `keyPages`, live SERP results, or user input; label proposed URLs clearly as `proposed`.
- Confirm cluster tag names and `tagMode` (`append` vs. `replace`) before calling `save_keywords` so existing user tags are never wiped unexpectedly.
- Keep the tone crisp, objective, and focused on site architecture.
