---
name: seo-audit
description: "Crawl a site with the local Quasarank auditor, read its issues, pages, and Lighthouse results, and recommend the one to three technical fixes most likely to protect or grow organic traffic."
---

# Quasarank Site Audit

## Goal

Turn a technical crawl of one website into a short, evidence-backed fix plan that a non-specialist can act on. Read the audit broadly, then recommend narrowly: lead with one to three concrete changes that remove a real obstacle for search engines or visitors, and explain why each one matters for this business.

Use this skill when the user asks for a technical SEO audit, a site health check, or "what should I fix first" on a site they own or manage. It works entirely from the local Quasarank crawler and the project's shared memory.

## Project context

- Resolve the project first. Call `list_projects` and match the site's domain; if nothing matches, offer to create one with `create_project` (a `name`, and the `domain` when known).
- Call `get_project_context` before crawling. This skill needs `business_overview`. When that section is blank, draft a description of the company from its start page, check the draft with the user in a single question, and save the agreed text with `update_project_context` using `{ section, content }` (section `business_overview`). Do not run the full setup interview here; suggest `seo-project-setup` at the end instead.
- Use `current_goal`, `positioning`, `competitors`, and `keyPages` to judge which pages matter most. A defect on a money page outranks the same defect on an archive page.
- Check the research log. If a site audit of the same domain is logged within the last 30 days, tell the user and ask whether to reuse it or crawl again.
- When you finish, write back what is durable:
  - the pages your recommendations name, with `{ addKeyPages }` (each row needs a `url` and a `role` of `hub`, `spoke`, `money`, or `other`, plus an optional `topic`);
  - a one-line summary with `{ appendResearchLog: { summary } }`, for example `{ appendResearchLog: { summary: "Site audit: example.com, 50 pages. Verdict: fix the redirect chain on /pricing first." } }`.

## Quasarank MCP tools

- `list_projects`, `create_project`: resolve or create the `projectId` every other call needs.
- `get_project_context`, `update_project_context`: read and update the project's shared memory.
- `run_site_audit`: starts a background crawl of a start `url`, returning an `auditId`. Lighthouse runs by default on a sample of page templates (`runLighthouse` defaults to true); pass `runLighthouse: false` for a fast crawl-only pass. Optional inputs: `maxPages` (default 50), `excludePaths` to skip sections such as `/tag/`, and `renderJavaScript: true` for sites whose content or links load client-side or whose bot protection refuses the plain crawler.
- `get_audit_status`: instant progress for one `auditId`: phase, pages crawled, Lighthouse progress, and terminal errors.
- `get_audit_issues`: the prioritized issue list, critical first. Filter with `severity` (`critical`, `warning`, `info`) or `issueType`. Every issue carries a `howToFix`.
- `get_audit_pages`: per-page crawl data (status code, title, word count, response time, missing alt text) with filters and sorting, to see which pages an issue touches.
- `get_audit_lighthouse`: Lighthouse category scores and Core Web Vitals (LCP, CLS, INP, TTFB) per tested page, on mobile and desktop.
- `get_ranked_keywords`: list the keywords the audited domain ranks for (`rank`, `searchVolume`, `trafficEstimate`, `relativeUrl`), so fixes can be prioritized on pages that already carry organic visibility. Paid call with 12-hour cache; page with `limit` and `offset`.

Optional paid context, used only when a candidate fix needs search-demand or authority evidence and the user agrees to the spend:

- `get_domain_overview`: the audited domain's estimated `organicTraffic` and `organicKeywords`, to judge how much visibility a sitewide defect puts at risk. Paid call with 12-hour cache.
- `get_backlinks_overview`: domain authority `rank`, `referringDomains`, and `backlinks`, to tell a technical blocker apart from an authority gap when a key page underperforms. Paid call with 6-hour cache.
- `research_keywords`, `get_keyword_metrics`: size the demand (`searchVolume`, `keywordDifficulty`, `cpc`, `intent`) behind the topic a broken or slow money page targets. Paid calls; pass `estimateOnly: true` first when spend is unclear.
- `get_serp_results`: check the live Google results for a key page's primary query, to confirm which page format wins and whether the defect plausibly costs a first-page position. Paid call with 12-hour cache.

`auditId` is required on every audit read tool. Take it from the `run_site_audit` response, or find an earlier audit with `list_site_audits`.

When the project has Google Search Console connected and a site bound, three free first-party tools add real search evidence:

- `get_search_console_performance`: clicks, impressions, CTR, and average position for the bound site, for example `dimensions: ["page"]`, `dateRange: "last_28_days"`, `rowLimit: 50`. Read-only.
- `inspect_urls`: Google URL Inspection for 1 to 10 URLs: index verdict, coverage state, Google-selected versus declared canonical, last crawl, and robots.txt state. A failure on one URL is reported inline on that URL and does not fail the rest. Read-only.
- `submit_indexnow_urls`: notify IndexNow search engines that specific pages changed. The first call creates the project key; hosts whose key file is missing or wrong are not submitted and come back with an exact remediation message to relay.

When Google Analytics 4 (GA4) is also connected with a property bound, one more free first-party tool ranks where fixes pay off most:

- `get_search_opportunities`: ranks the project's pages that sit in Search Console positions 4 to 20 by an opportunity score built from search demand (impressions), business value (GA4 Organic Search key events such as demo requests and signups, else engagement rate), and reachability (position). Pages GA4 did not report are listed unscored, and `scoreDataLimited` flags thresholded, sampled, or restricted GA4 data. Optional `startDate`, `endDate` (default the last 28 complete days), and `limit` (1 to 100). Read-only.

If a Search Console tool answers with `ok: false` and `connectionRequired: true`, or `get_search_opportunities` answers with `status: "error"` and an `actionUrl`, continue the audit without it and mention the link where the user can connect Google or bind a GA4 property.

## Workflow

1. **Orient.** Resolve the project, read the context, and confirm `business_overview`. Ask for the start URL if the user has not given one, and whether any sections should be excluded.
2. **Crawl.** Call `run_site_audit`. Tell the user Lighthouse is on by default and that a crawl-only pass with `runLighthouse: false` is faster if they only want structural issues. Keep the `auditId`.
3. **Wait.** Poll `get_audit_status` every minute or two until the status is terminal. While it runs, you may read the start page yourself to understand the site's page families (product, pricing, docs, blog, locations, and so on). If the crawl fails, is blocked, or finds only one page, diagnose that first: a site that refuses the crawler, redirects off-domain, or returns server errors is itself the leading finding. Suggest `renderJavaScript: true` when the status shows the crawler was blocked.
4. **Read critical issues, then warnings.** Call `get_audit_issues` with `severity: "critical"`, then `severity: "warning"`. Group issues by type and count the affected pages. Read `info` issues only when the higher tiers are empty.
5. **Find the affected pages.** Use `get_audit_pages` to see which pages each important issue touches and whether they are pages the business cares about (compare against `keyPages` and the page families from step 3). An issue on two thin archive pages is not the same as an issue on the pricing page.
6. **Read Core Web Vitals.** If Lighthouse ran, call `get_audit_lighthouse` and note the slowest templates on mobile. If it did not run, say so and offer a follow-up audit with Lighthouse on rather than guessing about speed.
7. **Cross-check with Search Console (when connected).** Call `get_search_console_performance` with `dimensions: ["page"]` to see which affected pages actually earn impressions and clicks, and weight issues on those pages higher. For pages with suspected indexing or canonical problems, call `inspect_urls` (up to 10 URLs) and compare Google's verdict and selected canonical with what the crawl found. Treat inline per-URL errors as "could not inspect", not as findings. When GA4 is bound too, call `get_search_opportunities` and check whether its top-ranked pages carry audit defects: a defect on a page that already converts buyers and sits just off the first results page is a strong candidate for the fix list. Treat unscored rows and `scoreDataLimited` as weaker evidence. When two candidate fixes are close and the user agrees to paid lookups, weigh them with `get_ranked_keywords`, `get_domain_overview`, `get_backlinks_overview`, `get_keyword_metrics` (or `research_keywords`), and `get_serp_results` on the affected pages' primary queries.
8. **Choose one to three fixes.** Prefer fixes that are concrete, bounded, and tied to a demonstrated problem on an important page: an indexing or access blocker, a broken internal path to a money page, a redirect chain on a key entry point, a canonical that points away from the page that should rank, or a mobile performance failure on a high-traffic template. Leave cosmetic or low-impact findings in the "also checked" table.
9. **Record.** Save the named pages with `{ addKeyPages }` and append the research-log summary with `{ appendResearchLog: { summary } }`. Once the user confirms fixes have shipped, offer `submit_indexnow_urls` for exactly the pages that changed. Offer `seo-project-setup` if the context was thin, or `seo-coach` for a plain-language walk-through. When the user wants to keep, revisit, or share the fix plan, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

1. **Verdict**: a single sentence that states the top fix and the evidence behind it.
2. **Fixes**: one to three numbered items, in priority order. For each:
   - **Where**: the page or template, with its URL.
   - **What we saw**: the issue type, how many pages it affects, and the evidence (status code, redirect target, metric value).
   - **Do this**: a short numbered sequence of imperative steps based on the issue's `howToFix` and adapted to this site.
   - **Why it matters**: one or two lines connecting the fix to search visibility or visitors for this business.
3. **Also checked**: a short table, `| Finding | Pages | Decision |`, for notable issues that did not make the list, each with a one-line reason.
4. **How this was made**: the `auditId`, the start URL, pages crawled, whether Lighthouse ran, whether Search Console data, URL Inspection, or search opportunities were used, the crawl date, and anything the audit could not establish.

Keep the whole answer within about two screens. If the audit finds nothing worth fixing, say what is healthy and what was not tested.

## Guardrails

- Never paste the full rule checklist or every issue row. The user asked for priorities, not an inventory.
- The first time a technical term appears (canonical, redirect chain, noindex, crawl depth, Core Web Vitals), add a short everyday explanation.
- A crawler warning is an observation, not proof of a ranking loss. Do not claim a penalty or a traffic drop the audit cannot show.
- Do not delete earlier audits unless the user explicitly asks; they are the baseline for the next comparison.
- Do not start a second crawl of the same site while one is running; poll the existing `auditId` instead.
- Use IndexNow for changed pages only: submit the specific URLs a shipped fix touched, never the whole site, and never on a schedule. Relay any key-file remediation message exactly.
- Confirm facts with the user before saving them to project context, and merge new text into existing sections rather than overwriting them.
- Write in a steady, matter-of-fact voice. Skip hype and padding, and reserve words like "critical" for problems that really are.
