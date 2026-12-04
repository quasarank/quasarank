---
name: seo-project-setup
description: "Onboard a website into Quasarank: optionally draft its brand identity, business overview, verified competitors, and research topics with research_project_website and save_project_website_setup, then complete goals, positioning, writing preferences, and key pages in shared project context."
---

# Quasarank Project Setup

## Goal

Capture what an agent needs to know about one website, once, and store it in the Quasarank project's shared context. Every other skill, the SAM assistant, and the user, through the Context view of the local workbench, read that context, so it outlives this session and this agent. This is an intake conversation, not an audit: keep it light and leave the user oriented rather than assigned homework.

Be friendly and practical. Ask questions in small batches of two or three, explain why an item matters only when that helps, and avoid jargon with beginners.

## Project context

The project context has four typed prose sections, plus curated lists and a research log:

- `business_overview`: what the products or services do, for which buyers and teams, in which markets and languages, and the site's stage (new, established, migrating, recovering).
- `current_goal`: what the user wants from organic search and generative AI visibility (GEO), with a metric and a timeframe.
- `positioning`: target audience and buying committee, the problem solved, the differentiator, and claims the user wants defended.
- `writing_preferences`: voice, banned words, and topics to avoid.
- Competitors, key pages, custom sections, and the research log.

`get_project_context` returns all of this plus a `missingSections` list. Sections hold prose of up to about 4,000 characters each: summarize the answers in short, dense paragraphs rather than recording the conversation.

## Quasarank MCP tools

- `list_projects`: the connectivity check and the way to find the `projectId`. If it fails, the Quasarank MCP server is not connected: ask the user to start `quasarank mcp --stdio` through their client, or `quasarank web` for the local HTTP endpoint, and stop, because nothing can be saved without it.
- `create_project`: create the project when none matches (`name`, plus optional `domain`, `locationCode`, and `languageCode`).
- `get_project_context`: read what is already known and what is missing.
- `research_project_website`: optional paid research step that inspects the target website and drafts a conversational brand `name`, `domain`, `overview`, verified `competitors` (up to 5), `suggestedTopics` (up to 5 topics with 5 buyer prompts each), and `suggestedKeywords` (up to 15 short seed terms). Draft-only: saves nothing until confirmed. Pass `estimateOnly: true` to preview the upper-bound USD cost before running.
- `save_project_website_setup`: saves the user-reviewed draft from `research_project_website` (`projectId`, `name`, `domain`, `overview`, `competitors`, plus optional `suggestedTopics` and `suggestedKeywords`). Sets `brandName` without altering the project name, fills missing context fields without overwriting existing saved lists, and never starts immediate paid AI tracking runs from MCP. Uses no credits.
- `find_serp_competitors`: optional paid SERP-competitor discovery across 1 to 100 priority `keywords` (using DataForSEO Labs with a 12-hour local cache and USD budget guardrails). Pass `excludeDomains` with the project's own domain and optional `market`, `locationCode`, `languageCode`, `resultTypes`, `includeSubdomains`, `sortBy`, `limit`, and `offset` to surface organic rivals for user confirmation before saving.
- `update_project_context`: apply an ordered batch of changes. This intake relies on these operations:
  - `{ brandName }` when updating the conversational brand name directly;
  - `{ section, content }` with section `business_overview`, `current_goal`, `positioning`, or `writing_preferences`;
  - `{ addCompetitors }` with rows of `{ domain, name?, notes? }`;
  - `{ addKeyPages }` with rows of `{ url, role, topic?, notes? }`, where `role` is `hub`, `spoke`, `money`, or `other`;
  - `{ customSection, title?, content }` for anything that fits no typed section, using a lowercase hyphenated slug such as `launch-plan`;
  - `{ appendResearchLog: { summary } }` when the session did research worth not repeating.
- `list_search_console_sites`: list the Google Search Console sites the project's connected Google account can read, with `permissionLevel`, `isSelected`, and `selectedSiteUrl`. Free and read-only.
- `set_search_console_site`: bind one `siteUrl` from `list_search_console_sites` to the project, exactly as listed (for example `sc-domain:` properties or URL-prefix properties). This is the only Search Console write and it is idempotent. Free.
- `get_search_console_performance`: read real clicks, impressions, CTR, and average position from the bound site (for example `dimensions: ["query"]`, `dateRange: "last_28_days"`, `rowLimit: 25`). Free and read-only.

- `list_google_analytics_properties`: list the Google Analytics 4 (GA4) properties the same connected Google account can read, with `propertyId`, `displayName`, `accountDisplayName`, and `isSelected`. Free and read-only.
- `set_google_analytics_property`: bind one `propertyId` (for example `properties/123456`) from `list_google_analytics_properties` to the project; the binding records the property's time zone and currency. This is the only Google Analytics write and it is idempotent. Free.

When a Search Console tool answers with `ok: false` and `connectionRequired: true`, it is not an error: tell the user what `reason` means (not connected, no site bound, reconnect needed, API disabled, or site no longer readable) and give them the `connectUrl` link to the project's Integrations page, where they connect Google. When a Google Analytics tool answers with `status: "error"` and an `actionUrl`, the `code` says what is missing (for example `not_connected` or `property_not_selected`): share the `actionUrl` link to the same Integrations page. Never ask for Google passwords or tokens.

## Workflow

1. **Connect and resolve the project.** Call `list_projects`. Match the user's website to a project by domain. If several could match, ask which one. If none does, offer `create_project`. Do not run audits just to test the connection.
2. **Read what is there.** Call `get_project_context`. Summarize in a few lines what is already known and list the `missingSections`. Confirm or correct existing entries instead of asking again; earlier sessions or other skills may already have filled some of it.
3. **Optional automated website draft.** When `business_overview` or competitors are still empty and the user wants a fast start, offer `research_project_website` for their primary domain (mentioning that it uses configured external LLM and search providers under local USD budget limits, and offering `estimateOnly: true` first if they want to check cost). Present the draft `name`, `overview`, verified `competitors`, `suggestedTopics`, and `suggestedKeywords` for confirmation. Once the user approves or edits the draft, call `save_project_website_setup` to save it cleanly without overwriting any existing saved lists. If the user prefers zero external spend or external keys are unconfigured, skip straight to manual interview below.
4. **Scope.** If `business_overview` was not already completed via setup, ask for the primary domain, other domains or subdomains, the core products or services and their capabilities, target countries and languages, the site's stage, and the publishing setup if it matters. Save the agreed result to `business_overview` right away with `update_project_context`.
5. **Goals.** Ask what the user wants from search and GEO: qualified demos, signups, pipeline, documentation reach, category authority, migration safety, or better rankings for priority pages. Help turn a vague goal into a measurable one with a timeframe, then save it to `current_goal`.
6. **Positioning and voice.** Ask who the offering is built for, the operational pain it solves, why buyers choose it over alternatives, best-fit and poor-fit customer segments, content that already converts, and topics to stay away from. Save to `positioning`, then ask about voice and banned words and save to `writing_preferences`.
7. **Competitors.** Review any verified competitors saved via `save_project_website_setup`, or ask the user which direct rivals and category alternatives they compete against. When the user is unsure who ranks against them in organic search and agrees to a paid lookup, optionally run `find_serp_competitors` across 5 to 20 priority category `keywords` (passing the project domain in `excludeDomains` and `resultTypes: ["organic", "featured_snippet"]`) to surface real SERP rivals, filtering out generic directories or media publishers. Confirm the shortlist with the user before saving each rival with `{ addCompetitors }` via `update_project_context`, one domain per row, with a brief note explaining its relevance.
8. **Key pages.** Ask for, or propose from the site, the pages that matter most: product and pricing money pages, comparison pages, documentation or topic hubs, and linkable assets such as benchmarks, studies, or interactive tools. Save 10 to 30 of them with `{ addKeyPages }`, each with a `role` and, where known, a `topic`. Pick the pages that matter; do not list the whole site.
9. **Search Console (optional, free).** Call `list_search_console_sites`. If it returns `connectionRequired: true`, share the `connectUrl` and move on; the user can connect Google later. If sites are listed and none is selected, confirm with the user which property matches the project domain, then bind it with `set_search_console_site`. Once a site is bound, a quick `get_search_console_performance` call (`dimensions: ["query"]`, `rowLimit: 25`) shows the queries already earning impressions, which sharpens `current_goal` and the key-page list. Do not change an existing binding without the user's confirmation. Once Google is connected on the Integrations page, call `list_google_analytics_properties`; if no property is selected, confirm which GA4 property tracks the project's site and bind it with `set_google_analytics_property`. If it answers `not_connected`, share the `actionUrl` and move on.
10. **Anything else.** Put durable context that fits no typed section, such as a launch plan or a migration history, in a `{ customSection, title?, content }` entry.
11. **Recommend one next workflow.** Suggest exactly one matching the user's immediate priority:
    - `keyword-research` to discover, size, and shortlist high-intent search opportunities;
    - `keyword-clustering` to group saved keywords by live SERP overlap into a 1:1 page plan;
    - `competitive-landscape` to benchmark organic footprint and authority across category SERP rivals;
    - `competitor-analysis` to deep-dive one named competitor's winning pages, keywords, and linkable assets;
    - `link-prospecting` to build a vetted outreach shortlist from competitor backlinks and category listicles;
    - `seo-audit` for a live site whose owner wants a prioritized list of technical fixes;
    - `seo-coach` when the user is new to SEO and GEO or unsure what to do next.

Save each step's answers as soon as the user agrees to them, so an interrupted session still leaves useful context behind.

## Output format

Finish with a checklist table:

| Step | Status | Notes | Next action |
| --- | --- | --- | --- |

Use one row per workflow step, with a status of done, partial, skipped, or blocked. Below the table, give a brief recap:

- Whether the MCP server answered, and which project is in use
- Domains covered
- Whether automated website research draft was saved
- The agreed goal
- A one-line positioning statement
- How many competitors were stored
- How many key pages were stored
- Whether Search Console is connected, and which site is bound
- Whether a Google Analytics property is bound, and which one
- Context sections that are still empty
- The one workflow to run next

Close by pointing out that the local Quasarank workbench shows all of this under the project's Context view, where the user can review or change any entry.

## Guardrails

- Confirm facts with the user before saving them. Drafts from `research_project_website` are proposals only and are persisted via `save_project_website_setup` or `update_project_context` only after user confirmation.
- Writing a typed section with `update_project_context` replaces it. When a section already has text, merge the new answers into it instead of discarding what was there.
- Keep setup focused on context. Do not start a site audit or paid keyword research unless the user asks.
- Binding a Search Console site with `set_search_console_site` is the only Search Console write; every other Search Console tool is read-only. Likewise, `set_google_analytics_property` is the only Google Analytics write; do not change an existing GA4 binding without the user's confirmation.
- When web reading is used for positioning, separate what a source says from what you inferred.
- Never store secrets, passwords, or access tokens in project context.
