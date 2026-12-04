---
name: ai-visibility-audit
description: "Audit Generative Engine Optimization (GEO) visibility across tracked AI answers, citation sources, and trends, cross-check cited sources with live SERP and backlink authority, and recommend 1 to 3 concrete third-party placement or owned-page moves."
---

# Quasarank AI Visibility Audit

## Goal

Diagnose how often AI assistants mention and cite a brand compared with its rivals across tracked buyer prompts, inspect the exact answers and third-party sources shaping those recommendations, cross-check citation leaders against live Google SERP and backlink authority, and turn the evidence into 1 to 3 concrete GEO moves.

Use this skill when a team wants a full AI visibility audit, needs to understand why competitors get recommended by ChatGPT, Claude, Gemini, Perplexity, or Google AI Overviews while their brand does not, or needs to set up, price, and audit a tracked prompt baseline with explicit cost confirmation.

## Project context

- Resolve the project first with `list_projects`. Match by domain; if several could match, ask which one.
- Call `get_project_context` before reading or configuring tracking. Read `business_overview`, `current_goal`, `positioning`, `competitors`, `keyPages`, and `researchLog`.
- Check `researchLog` for an AI visibility audit completed within the last 30 days. Reuse recent findings and explain what already exists before running new paid checks or SERP/backlink lookups.
- Call `get_ai_visibility_tracker` (free) immediately to see whether tracking is configured, which engines and prompts are active, who the target and competitor brands are, and what `recentRuns` exist.
- On finish, persist only confirmed durable takeaways via `update_project_context`:
  - add confirmed newly prioritized owned pages or comparison hubs with `{ addKeyPages }` (`url`, `role` of `hub`, `spoke`, `money`, or `other`, optional `topic`);
  - append a one-line audit summary with `{ appendResearchLog: { summary } }`, naming the run date, engines, coverage, mention/citation rates, and top move.

## Quasarank MCP tools

- `list_projects`: resolve `projectId`, domain, and default market (`locationCode`, `languageCode`). Uses no credits.
- `get_project_context`, `update_project_context`: read shared memory and save confirmed `addKeyPages` and `appendResearchLog` entries. Uses no credits.
- `get_ai_visibility_tracker`: inspect tracker settings, active and archived prompts, resolved target and competitor brands, per-engine market capabilities, `recentRuns`, and `nextStep`. Uses no credits.
- `get_ai_visibility_run`: check status, 3-state observation counts (`answeredCount`, `noAnswerCount`, `failedCount`, `pendingCount`), per-engine breakdown, and `pollAfterSeconds` for one `runId`. Uses no credits.
- `get_ai_visibility_results`: single run-wide read of paginated prompt/engine observations, answered-only brand `summaries` (`mentionRate`, `citationRate`, `avgPosition`), and 3-state `coverage`. Omit `runId` to read the latest baseline or scheduled run (never manual spot-checks); defaults to `branded: "neutral"`, and supports `competitorGap: true`, `topic`, `engines`, `promptId`, `includeHistory`, `cursor`, and `limit`. Uses no credits.
- `get_ai_visibility_sources`: single run-wide aggregation of cited URLs or domains (`groupBy: "url"` or `"domain"`, `ownership: "all"`, `"own"`, `"competitor"`, or `"other"`) with citation counts, `answerCount`, `avgRank`, `engineCounts`, and `supportingObservationIds`. Uses no credits.
- `get_ai_visibility_answer`: read one stored observation (`observationId`, optional `full: true`) with cleaned `answerText`, raw `answerMarkdown`, ranked `sources`, and brand `mentions`. Uses no credits.
- `get_ai_visibility_trend`: compute 90%-coverage-gated Matched-Cells trend comparisons over `days` (`7`, `28`, or `90`) for a prompt cohort (`branded: "neutral"`, `"branded"`, or `"all"`). Publishes deltas only when `comparison` is `comparable`; suppresses deltas on `incomplete`, `scope_changed`, `no_previous`, or `no_data`. Uses no credits.
- `estimate_ai_visibility_cost`: zero-cost offline USD and credit-equivalent pricing for current or hypothetical tracker edits (`patch`, `scheduleInterval`, `promptIds`), returning `scheduledCostUsd`, `runNowCostUsd`, `monthlyCostUsd`, and `warnings`. Always call before `run_ai_visibility_check` or enabling a schedule.
- `save_ai_visibility_tracker`: create or update tracker `engines`, market (`locationCode`, `languageCode`), `prompts`, or `archivePromptIds` after user confirmation. Uses no credits.
- `set_ai_visibility_schedule`: enable or pause recurring checks (`enabled`, optional `scheduleInterval` of `daily`, `weekly`, or `monthly`, and `scheduleTime`). Enabling for the first time with no prior baseline/scheduled run automatically starts a baseline run, so always price with `estimate_ai_visibility_cost` and confirm with the user first.
- `run_ai_visibility_check`: start an on-demand paid check (`maxCostUsd` required, optional `promptIds` for a targeted spot-check) ONLY after running `estimate_ai_visibility_cost` and receiving explicit user approval. Poll with `get_ai_visibility_run`.
- `research_ai_visibility_prompts`: optional 24-hour cached buyer-question discovery (`keyword`) when the tracker lacks key unbranded buyer prompts. Paid call; never exposes fabricated AI search volume.
- `explore_prompt`: optional stateless 7-day cached side-by-side comparison (`prompt`, `models`, `highlightBrand`, `webSearch`, `webSearchCountryCode`) to test live prompt variations or inspect `fanOutQueries` for 1 to 3 critical gap prompts. Paid call on cache miss.
- `get_serp_results`: live Google organic SERP check for 1 to 10 `queries` (`depth`, `finalUrls`) to see whether the top third-party cited pages also rank on Google page one and which owned page formats win the underlying searches. Paid call with 12-hour cache.
- `get_ranked_keywords`: list the Google keywords our domain or a cited competitor ranks for, including `resultTypes: ["ai_overview_reference"]` to see which terms already earn an AI Overview citation, so GEO gaps can be compared with classic SEO positions. Paid call with 12-hour cache; page with `limit` and `offset`.
- `get_backlinks_overview`: compare domain authority `rank`, `referringDomains`, `backlinks`, and `spamScore` (`hideSpam: true` default) for our domain, top competitors, and key third-party publications cited by AI models. Paid call with 6-hour cache.

## Workflow

1. **Orient and verify tracker and run availability.** Call `list_projects`, `get_project_context`, and `get_ai_visibility_tracker`. Check `recentRuns` for a completed baseline or scheduled run (or an active running job to poll with `get_ai_visibility_run`).
2. **Handle unconfigured or stale tracking only with explicit cost approval.** If no tracker or completed run exists (or the user asks to refresh data or add prompts):
   - Optionally discover missing buyer prompts via `research_ai_visibility_prompts` (or suggest `ai-prompt-research` for a full discovery session).
   - Call `estimate_ai_visibility_cost` (passing any proposed `patch`, `scheduleInterval`, or `promptIds`) and present the exact USD estimate (`runNowCostUsd`, `scheduledCostUsd`, `monthlyCostUsd`) and any `warnings` to the user.
   - Wait for explicit user confirmation before calling `save_ai_visibility_tracker`, `set_ai_visibility_schedule`, or `run_ai_visibility_check` (setting `maxCostUsd` to the user-approved ceiling).
   - If a run is active, poll `get_ai_visibility_run` respecting `pollAfterSeconds` until terminal.
3. **Pull run-wide visibility, sources, and trend in single calls.** Never loop prompt-by-prompt when a run-wide read answers the question:
   - Call `get_ai_visibility_results` (omitting `runId` to read the latest baseline or scheduled run, `branded: "neutral"`, `limit: 50`) to capture brand-vs-competitor `summaries`, 3-state `coverage`, and top gap rows. Make a second focused call with `competitorGap: true` if needed to isolate prompts where competitors appear and our brand does not.
   - Call `get_ai_visibility_sources` run-wide with `groupBy: "domain"` and `ownership: "all"` (and a focused `groupBy: "url"`, `ownership: "other"` call when needed) to identify which third-party publications, review sites, docs, or competitor pages drive the most citations.
   - Call `get_ai_visibility_trend` (`days: 28` or `7`, `branded: "neutral"`) to check whether mention and citation rates are improving or slipping. Report deltas ONLY when `comparison` is `comparable`; otherwise state the exact reason (`incomplete`, `scope_changed`, `no_previous`, or `no_data`).
4. **Inspect 2 to 3 full answers to understand the narrative.** Pick 2 to 3 high-priority `observationId` entries from `get_ai_visibility_results` (especially high-value competitor-gap prompts or prompts where `supportingObservationIds` show heavy third-party citation concentration) and call `get_ai_visibility_answer`. Read the actual prose and ranked `sources` to see how AI frames the category, what criteria it uses to recommend rivals, and why our brand is omitted or weakly positioned. Optionally run `explore_prompt` on 1 to 2 decisive prompts to inspect `fanOutQueries` and verify cross-model differences.
5. **Cross-check top cited sources with live SERP and authority data.** Take the 2 to 4 most influential third-party cited sources or underlying category search queries uncovered in steps 3 and 4:
   - Call `get_serp_results` on the corresponding buyer queries (from the prompt themes or observed `fanOutQueries`) to check whether AI engines are citing the exact pages ranking on Google page one and what page format wins.
   - Call `get_backlinks_overview` on our domain and 2 to 3 top cited third-party or rival domains to judge whether our owned pages can directly outrank cited incumbents or whether earning inclusion on already-cited third-party pages is the faster path.
6. **Prioritize 1 to 3 concrete GEO moves.** Synthesize findings into 1 to 3 specific, high-leverage actions:
   - **Third-party placement move**: earning accurate inclusion, updated reviews, or benchmark coverage on specific third-party publications or category roundups already cited across multiple AI answers;
   - **Owned-page upgrade or build**: shipping or upgrading a concrete product, comparison, integration, or documentation page with the exact structured proof, pricing clarity, or technical criteria AI answers look for;
   - **Coverage or prompt-set hygiene** (only if a critical tracking blind spot or engine mismatch dominates).
7. **Deliver the audit directly in Markdown and confirm writes.** Present the Verdict, The moves, and supporting tables directly in the conversation. Confirm with the user before writing `{ addKeyPages }` or `{ appendResearchLog: { summary } }` via `update_project_context`, or before modifying tracker settings via `save_ai_visibility_tracker` or `set_ai_visibility_schedule`. Suggest `ai-prompt-research` if the tracked prompt set needs broader buyer discovery, or `link-prospecting` if closing the domain authority gap is the primary blocker. When the user wants to keep, revisit, or share the audit, deliver it via `seo-report`, which saves this same report as a sandboxed HTML report in the project.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence stating our neutral-prompt mention rate and citation rate versus the leading competitor (with run coverage) and naming the single highest-leverage GEO move.
2. **The moves**: 1 to 3 numbered GEO moves in priority order targeting concrete third-party placements or owned-page improvements. Structure every move with these exact labels:
   - **Facts**: brand vs. competitor `mentionRate` and `citationRate`, 3-state coverage (`answered` / `expected`), relevant trend status, concrete evidence from `get_ai_visibility_answer` (how rivals were framed and what was missing for our brand), cited third-party domains/URLs, and cross-checked `get_serp_results` or `get_backlinks_overview` signals.
   - **Do this**: exact execution steps — specific third-party URLs/publications to update or pitch (without inventing contacts) OR exact owned page URL (existing `keyPages` URL or proposed path + `role`) and the concrete proof points, comparison tables, or technical details to add.
   - **Why**: one or two lines explaining how this move directly addresses why AI assistants currently omit or under-cite our brand for buyers.
3. **Supporting data tables**: include two concise Markdown tables with `pick` rows marked first:

**Brand visibility benchmark table**:

| Status | Brand | Role | Answered | Mention Rate | Citation Rate | Avg Position | Trend Delta |
| --- | --- | --- | --- | --- | --- | --- | --- |

**Top cited sources and action table** (mark priority targets with `pick` at the top, followed by `monitor` or `own`):

| Status | Source Domain / URL | Ownership | Citations | Answers | Avg Rank | SERP / Authority Signal | Recommended Action |
| --- | --- | --- | --- | --- | --- | --- | --- |

4. **How this report was made**: project name and domain, `runId`, run trigger and date, active engines, market (`locationCode`, `languageCode`), prompt cohort (`neutral` vs. `branded`), 3-state coverage counts (`answered`, `no_answer`, `failed`), trend comparison status (`comparable` vs. suppressed reason), `observationId` rows inspected with `get_ai_visibility_answer`, tools called, and limitations (such as non-deterministic model phrasing across runs or unverified third-party editorial contacts).

## Guardrails

- **Strict paid-run confirmation gate**: NEVER call `run_ai_visibility_check` or enable a first-time baseline via `set_ai_visibility_schedule` without first calling `estimate_ai_visibility_cost`, sharing the exact USD estimate with the user, and getting explicit approval (including the approved `maxCostUsd` ceiling when calling `run_ai_visibility_check`).
- **Run-wide first**: always use single run-wide calls to `get_ai_visibility_results`, `get_ai_visibility_sources`, and `get_ai_visibility_trend` before drilling into 2 to 3 selected answers via `get_ai_visibility_answer`. Do not spam dozens of per-prompt calls.
- **Honest coverage and trend reporting**: always report 3-state coverage (`answered`, `no_answer`, `failed`) alongside rates. Never claim a trend increase or drop when `get_ai_visibility_trend` reports `incomplete`, `scope_changed`, `no_previous`, or `no_data`.
- Separate unbranded buyer discovery (`branded: "neutral"`) from branded prompts so brand-name lookups never mask weak category visibility.
- Gloss GEO and authority terms on first mention (for example, "mention rate (share of answered prompts naming your brand)", "citation rate (share of answered prompts linking to your domain)", "Matched-Cells trend (comparing only prompt-engine pairs present in both periods at 90% or higher coverage)", "referring domains (distinct websites linking to a domain)").
- Never fabricate citations, answer text, SERP positions, backlink counts, or publisher contact emails.
- Confirm any writes to `update_project_context`, `save_ai_visibility_tracker`, or `set_ai_visibility_schedule` before calling them.
- Keep the tone direct, analytical, and focused on the user's market, using pure GEO terminology; skip hype and consumer-marketing advice.
