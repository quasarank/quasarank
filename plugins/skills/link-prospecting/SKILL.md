---
name: link-prospecting
description: "Identify, qualify, and prioritize backlink prospects from competitor backlink profiles and live category SERP listicles, deliver up to three outreach-angle moves, and draft personalized outreach copy without inventing contacts."
---

# Quasarank Link Prospecting

## Goal

Build a clean, high-relevance backlink prospect list grounded in real competitor backlinks and live Google category SERPs, qualify every prospect for editorial fit and spam cleanliness, recommend up to three focused outreach angles, and draft tailored outreach copy ready for human verification — without ever inventing contact names or email addresses.

Use this skill when a site needs authoritative editorial links to close a domain-authority gap, wants to earn inclusion in category roundups and integration ecosystems, or wants to replicate links pointing to competitors' strongest resources or broken pages.

## Project context

- Resolve the project with `list_projects` and call `get_project_context` (`business_overview`, `current_goal`, `positioning`, `writing_preferences`, `competitors`, `keyPages`, and `researchLog`).
- Review `keyPages` to identify what is actually linkable on our site today (benchmarks, original research, technical documentation, free tools, calculators, integration guides, or category hubs). Strong outreach pitches a genuinely useful resource or product angle, rarely a cold homepage link swap.
- Check `researchLog` for backlink or link-prospecting work in the last 30 days so you avoid repeating paid backlink pulls.
- On finish, persist only confirmed updates via `update_project_context`:
  - add newly confirmed rivals (`{ addCompetitors }`) or linkable target pages (`{ addKeyPages }`);
  - append a one-line summary with `{ appendResearchLog: { summary } }`.

## Quasarank MCP tools

- `list_projects`: resolve `projectId`, domain, and default market. Uses no credits.
- `get_project_context`, `update_project_context`: read positioning, `writing_preferences`, `competitors`, and `keyPages`; save confirmed updates and `appendResearchLog` entries. Uses no credits.
- `find_serp_competitors`: discover direct rivals across priority category `keywords` when stored `competitors` are thin (`excludeDomains` with the project domain, `resultTypes: ["organic", "featured_snippet"]`). Paid call with 12-hour cache.
- `research_keywords`: optional expansion of 1 to 5 category or comparison seeds (for example, `"best * software"`, `"best * suppliers"`, or `"* alternatives"`) to find active listicle and roundup queries (`estimateOnly: true` / `maxCostUsd` supported). Paid call with 24-hour cache.
- `get_domain_overview`: verify that our site, benchmark rivals, or top candidate publishers have real organic search visibility (`organicTraffic`, `organicKeywords`) rather than being dormant or link-farm domains. Paid call with 12-hour cache.
- `get_ranked_keywords`: confirm a candidate publisher ranks for buyer-relevant terms (`rank`, `searchVolume`, `trafficEstimate`, `relativeUrl`, with `maxRank: 20`) before it goes on the outreach list, so links come from pages with real topical search visibility. Paid call with 12-hour cache.
- `get_backlinks_overview`: baseline authority (`rank`, `referringDomains`, `backlinks`, `brokenBacklinks`, `spamScore`, and top referring domains, with `hideSpam: true` default) for our domain and 2 to 3 key competitors. Paid call with 6-hour cache.
- `get_backlinks_profile`: extract individual referring pages pointing to competitors (`mode: "one_per_domain"`, `hideSpam: true`, `sortField: "domainRank"` or `"rank"`, `sortOrder: "desc"`, and `filters` such as `linkType: "dofollow"`, `hideLost: true`, `hideBroken: true`, `minDomainRank`, `maxSpamScore`, or `include`/`exclude` URL substrings). Returns `domainFrom`, `urlFrom`, `urlTo`, `domainFromRank`, `spamScore`, `dofollow`, `anchor`, `isBroken`, and `firstSeen`. Paid call with 6-hour cache.
- `get_serp_results`: pull live Google top-10/20 pages for category listicles, software roundups, resource guides, and integration lists (`queries`, optional `depth`, `finalUrls: true`) to uncover active editorial pages already ranking for buyer queries. Paid call with 12-hour cache.

## Workflow

1. **Orient and establish our linkable asset inventory.** Call `list_projects` and `get_project_context`. Confirm which 1 to 3 pages on our site (existing `keyPages` or planned assets) are worth pitching, plus our authority baseline via `get_backlinks_overview`. Confirm 2 to 3 direct rivals (using `find_serp_competitors` if `competitors` is empty).
2. **Mine competitor backlink profiles for repeatable link angles.** Call `get_backlinks_overview` and `get_backlinks_profile` on 2 to 3 relevant competitors using `mode: "one_per_domain"`, `hideSpam: true`, `sortField: "domainRank"`, and clean `filters` (`linkType: "dofollow"`, `hideLost: true`, `minDomainRank` appropriate to the niche, staying within the 8-slot filter limit where `hideSpam` uses 2 slots and `subfolder` uses 4 slots). Highlight:
   - **Multi-rival intersect domains**: publishers linking to 2 or more direct competitors that do not yet mention us;
   - **Resource and comparison citations**: editorial articles citing a competitor's guide, study, or tool where we have a stronger or fresher resource;
   - **Broken-link opportunities**: high-authority pages linking to broken competitor URLs (`brokenBacklinks` / `isBroken`) when we hold a live replacement asset.
3. **Mine live category and comparison SERP listicles.** Pick 3 to 6 buyer-facing roundup or resource queries (optionally discovered via `research_keywords`, such as `"best <category> platforms"`, `"<category> tools comparison"`, or `"<ecosystem> integrations"`). Call `get_serp_results` (with `finalUrls: true` when unwrapping redirects helps) to extract editorial listicles, analyst roundups, and partner directories that already rank in Google and omit our brand.
4. **Qualify every prospect strictly for relevance and cleanliness.** Rely on `hideSpam: true` to exclude high-spam rows server-side (`spamScore >= 40` on backlinks, `> 40` on referring domains), and manually filter out scraped directories, coupon sites, generic news aggregators, user-generated spam forums, residual elevated-`spamScore` domains, and off-topic consumer publishers. For top prospects discovered from SERPs whose traffic or legitimacy is unclear, spot-check with `get_domain_overview`. Keep 10 to 20 vetted prospects ranked by editorial fit, `domainFromRank`, spam cleanliness, and realistic pitch win rate.
5. **Select up to three outreach-angle moves.** Group the best prospects into 1 to 3 concrete outreach campaigns (for example: Category Listicle Inclusion, Competitor Resource-Gap Pitch, Partner/Integration Co-Listing, or Broken-Resource Replacement) so execution stays focused and measurable.
6. **Draft concise, personalized outreach copy.** For each selected move, write one short, plain-English email template grounded in `positioning` and `writing_preferences`, referencing the specific article angle and our concrete value add (new benchmark data, updated comparison details, working replacement guide, or mutual integration documentation). Use explicit placeholders such as `[Editor Name]` and `[Verify contact via publisher masthead or team page]` — never invent a person's name, job title, or email address.
7. **Deliver the report and confirm write-back.** Present the structured Markdown report directly in the conversation. Confirm with the user before saving newly validated rivals (`{ addCompetitors }`), linkable assets (`{ addKeyPages }`), and the research summary (`{ appendResearchLog: { summary } }`) via `update_project_context`. Suggest `competitor-analysis` if the user wants to design a new linkable asset from scratch, or `seo-audit` if target landing pages have technical issues before outreach begins. When the user wants to keep, revisit, or share the prospect list and outreach drafts, deliver them via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence stating our current authority gap and the single highest-return outreach angle to launch first.
2. **The moves**: 1 to 3 numbered outreach-angle moves in priority order. Structure each move with these exact labels:
   - **Facts**: prospect count in this cohort, representative referring domains with `domainFromRank` and `spamScore`, which competitors or SERP queries they currently cite, and which linkable asset on our site matches them.
   - **Do this**: concrete outreach execution steps (which pages to verify, what editorial value to lead with, how to find the right editor via the site's masthead/author bio, and the tailored outreach draft using `[Placeholder]` contact tokens).
   - **Why**: one or two lines explaining why these publishers are likely to respond and how links from this cohort move both organic rankings and GEO brand citations.
3. **Supporting data table**: a prioritized prospect table with `pick` rows marked first:

| Status | Prospect Domain | Source Page / SERP Context | Domain Rank | Spam Score | Outreach Angle | Cited Rival or Query | Our Target Asset |
| --- | --- | --- | --- | --- | --- | --- | --- |

Place `pick` rows first (the immediate outreach batch), followed by `hold` or `skip` rows with a concise qualification reason.
4. **How this report was made**: project domain, rivals analyzed, SERP queries checked, tools called, `get_backlinks_profile` filters (`mode`, `hideSpam`, `sortField`, `filters`), qualification criteria applied, research date, and explicit note that contact emails and editorial ownership were not fabricated and must be verified manually before outreach.

## Guardrails

- Never invent contact names, roles, or email addresses. Quasarank tools do not look up personal contact details; always use explicit placeholders and state that contacts must be verified from public publisher pages.
- Never recommend paid link schemes, PBNs, automated comment spam, or reciprocal link farms. Every prospect must pass editorial relevance and low-spam (`hideSpam: true`) screening.
- Stay within `get_backlinks_profile` server-side filter budgets (8 combined slots max: `subfolder` takes 4, `hideSpam` takes 2).
- Gloss backlink metrics on first use (`domainFromRank`, `referringDomains`, `spamScore`, `dofollow`, and anchor text).
- Do not guess domain authority, spam score, or organic traffic; report only values returned by Quasarank tools or mark them unverified.
- Confirm any updates before calling `update_project_context`.
- Write direct, respectful outreach drafts free of flattery, fake urgency, or generic "loved your article" openers.
