---
name: ai-prompt-research
description: "Discover, filter, and cluster buyer questions for Generative Engine Optimization (GEO), inspect live AI citation gaps, and shortlist 10 to 20 prompts worth tracking without starting paid tracker collection."
---

# Quasarank AI Prompt Research

## Goal

Uncover the real questions buyers ask AI assistants when evaluating your category, cluster them by buyer intent, inspect where competitors or third-party sources win citations today, and deliver a focused shortlist of 10 to 20 neutral buyer prompts worth tracking.

Use this skill when a team wants to understand which category prompts matter for Generative Engine Optimization (GEO), expand an existing AI visibility prompt set, or validate how AI assistants answer key buyer questions before committing to recurring tracking. This skill is research-focused: it never adds shortlisted prompts to a tracker or launches immediate paid tracking runs, and it only invokes optional setup seeding (`complete_ai_research_setup`) with explicit user confirmation after disclosing that seeding creates an enabled weekly ChatGPT tracker when no tracker exists and project context is already complete.

## Project context

- Resolve the project first with `list_projects`. Match the user's domain; if several could match, ask which one.
- Call `get_project_context` before researching prompts. Read `business_overview`, `current_goal`, `positioning`, `competitors`, `keyPages`, and `researchLog`. Stage 2 relevance filtering in `research_ai_visibility_prompts` relies directly on `business_overview`: if it is empty or thin, ask two quick questions about the product, target buyer, and category, confirm the summary, and save it with `update_project_context` (`{ section: "business_overview", content }`).
- Check `researchLog` for AI prompt research completed within the last 30 days. Reuse recent findings and cached topics instead of repeating paid discovery.
- Call `get_ai_visibility_tracker` (free) to see which `topics` and `prompts` are already tracked so research targets genuine blind spots rather than duplicates.
- Call `list_saved_keywords` (free) to inspect existing saved search terms and tags that can serve as high-intent research seeds.
- On finish, persist only confirmed research notes via `update_project_context` (`{ appendResearchLog: { summary } }`), naming the seeds researched, market, top citation gap, and count of shortlisted prompts. Confirm any saved keyword list changes before calling `update_ai_research_keywords` with `add` or `remove`.

## Quasarank MCP tools

- `list_projects`: resolve `projectId`, primary domain, and default market (`locationCode`, `languageCode`). Uses no credits.
- `get_project_context`, `update_project_context`: read shared project memory and save confirmed `business_overview` updates or `{ appendResearchLog: { summary } }` entries. Uses no credits.
- `get_ai_visibility_tracker`: inspect existing tracked topics, active prompts, target brand, competitors, and configured engines. Uses no credits.
- `list_saved_keywords`: load saved project keywords and tags to mine buyer seed topics. Uses no credits.
- `get_search_console_performance`: when Google Search Console is connected, read the question-style and long-tail queries that already earn the site impressions (for example `dimensions: ["query"]`, `rowLimit: 250`, a `query` filter with `operator: "contains"`) as first-party buyer-language seeds. Read-only and free; when it answers `connectionRequired: true`, continue without it and mention the `connectUrl`.
- `complete_ai_research_setup`: bootstrap or verify Prompt Research readiness (`projectId`). Short-circuits at zero cost with `status: "ready"` when a tracker already exists. Otherwise researches the project website: returns `status: "review"` with a website research draft when `business_overview` or `competitors` are missing (review with the user and hand off to `seo-project-setup`, or save confirmed fields with `update_project_context`), or—when both `business_overview` and `competitors` are already populated—seeds an initial enabled weekly ChatGPT tracker (up to 3 topics / 15 prompts, registering its recurring weekly schedule) alongside seeded research keywords and returns `status: "ready"`. Never launches immediate baseline answer collection; however, because it creates an enabled weekly tracker when context is already complete, only call it after disclosing that side effect and getting explicit user confirmation (or skip it in favor of manual seed keywords if the user wants zero tracker state created).
- `update_ai_research_keywords`: read or maintain the project's saved AI research keywords (up to 100 entries, 1 to 100 characters each). Calling it with neither `add` nor `remove` performs a zero-cost read returning merged `keywords` and `trackedTopics`; supplying `add` prepends or moves items to the top of the saved list, and `remove` deletes saved items.
- `research_ai_visibility_prompts`: run 2-stage 24-hour cached buyer-question discovery for one `keyword` (1 to 100 characters). Stage 1 recalls candidate questions from DataForSEO's LLM Mentions dataset; Stage 2 filters them against `business_overview` and merges near-duplicate phrasings into primary `text` plus `variants`, returning `sources`, `ownDomainCited`, `brandMentioned`, `tracked`, `cacheHit`, `semanticTopics`, and `estimatedCostUsd`. Questions are ordered by relative demand; raw AI search volume is intentionally omitted.
- `generate_ai_visibility_prompts`: draft up to 5 editable, neutral buyer prompt suggestions for an optional `topic` (requires `locationCode` and `languageCode`; supports `excludePrompts` up to 10) based on saved project context and competitors to fill buyer-stage gaps missing from dataset recall. Saves nothing to the tracker.
- `explore_prompt`: run a stateless live side-by-side comparison for one candidate `prompt` (1 to 500 characters) across 1 to 4 models (`chat_gpt`, `claude`, `gemini`, `perplexity`; defaults to `["chat_gpt"]` and `webSearch: true`, auto-resolving the project market country when `webSearchCountryCode` is omitted and supported by every requested model). Supports optional `highlightBrand` at zero extra cost across a 7-day local cache, returning answer prose, `brandMentioned`, `citations`, and `fanOutQueries`.

## Workflow

1. **Orient and audit existing inventory.** Call `list_projects`, `get_project_context`, `get_ai_visibility_tracker`, and `list_saved_keywords`. When Search Console is connected, call `get_search_console_performance` and note question-style queries (how, what, which, best, versus) that buyers already use to reach the site; they make strong GEO seed themes. Confirm the target buyer persona, product or service category, and market (`locationCode`, `languageCode`).
2. **Prepare the research keyword pool.** Call `update_ai_research_keywords` with no `add` or `remove` arguments (zero-cost read) to inspect saved `keywords` and active `trackedTopics`. If no tracker exists and seed topics are empty, you may offer `complete_ai_research_setup` only after disclosing both that website research uses configured external providers and that, when `business_overview` and `competitors` are already populated, `complete_ai_research_setup` also seeds an initial enabled weekly ChatGPT tracker (up to 3 topics / 15 prompts on a recurring weekly schedule, with no immediate baseline run). Wait for explicit user confirmation before calling `complete_ai_research_setup`; if the user wants zero tracker state or recurring schedule created, skip `complete_ai_research_setup` and proceed directly with manual seed keywords. If `complete_ai_research_setup` returns `status: "review"`, present the draft to the user and either save confirmed context via `update_project_context` or suggest `seo-project-setup` before continuing. Once the user confirms 3 to 6 priority seed themes (core category, problem or use-case questions, compatibility or integrations, compliance or specifications, or competitor comparisons), optionally persist them with `update_ai_research_keywords`.
3. **Discover buyer questions across priority themes.** Call `research_ai_visibility_prompts` on 3 to 5 focused seed keywords one at a time, starting with the core category and highest-value themes. Review the returned `prompts`, `variants`, `sources`, `ownDomainCited`, `brandMentioned`, `tracked`, and `semanticTopics`. Keep discovery disciplined to control paid API spend and note any Stage 1 or Stage 2 `cacheHit` reuse.
4. **Fill thin buyer-stage angles with neutral prompt drafts.** Where dataset recall misses an important buyer stage (for example, mid-market security requirements, enterprise migration comparisons, or narrow vertical workflows), call `generate_ai_visibility_prompts` for those 1 to 2 topics, passing already discovered or tracked questions in `excludePrompts` so suggestions stay fresh and unbranded.
5. **Cluster by buyer intent and shortlist 10 to 20 exact prompts.** Group the strongest untracked (and key tracked benchmark) prompts into clean buyer-intent clusters:
   - **Category discovery**: buyers asking which tools exist for a job-to-be-done;
   - **Workflow and use-case evaluation**: buyers asking how to solve a specific operational or technical problem;
   - **Comparison and alternatives**: buyers weighing trade-offs between approaches or rival platforms;
   - **Integration, security, and procurement**: buyers checking stack fit, compliance, or deployment criteria.
   Deduplicate close phrasings so each shortlisted prompt tests a distinct buying question. Select 10 to 20 exact, neutral prompts worth tracking.
6. **Spot live citation gaps with `explore_prompt`.** Pick 2 to 4 highest-leverage shortlisted prompts (favoring prompts where `ownDomainCited` is false or `brandMentioned` is false) and call `explore_prompt` across 1 to 2 relevant models (passing the project's brand name in `highlightBrand`). Inspect which competitors are named, which third-party publications or owned pages earn `citations`, and which `fanOutQueries` the model searches behind the scenes.
7. **Deliver the research brief directly in Markdown and confirm lightweight writes.** Present the Verdict, The moves, the 10 to 20 exact prompts worth tracking, and the grouped Markdown table directly in the conversation. Confirm with the user before saving any new research keywords (`update_ai_research_keywords`) or logging the summary (`update_project_context` with `{ appendResearchLog: { summary } }`). Hand off to `ai-visibility-audit` if the user wants to add these confirmed prompts to their tracker, estimate cost, and audit live visibility.

## Output format

Deliver the full report directly as structured Markdown in the conversation using this exact shape:

1. **Verdict**: one direct sentence stating the biggest buyer-question theme, where our brand is missing from AI answers or citations today, and the single clearest opportunity.
2. **The moves**: at most 2 opening content or citation-gap moves PLUS 1 final tracking move (in priority order). Structure every move with these exact labels:
   - **Facts**: intent cluster, representative buyer questions and variant counts, whether our brand was mentioned or cited in `research_ai_visibility_prompts` and `explore_prompt`, top cited third-party or competitor domains, and observed `fanOutQueries`.
   - **Do this**: concrete next step — for opening moves, the exact owned page or third-party placement angle needed to win citations; for the final tracking move, the exact prompt group and recommended next step in `ai-visibility-audit` (remembering never to write shortlisted prompts to the tracker or launch immediate paid collection from this skill).
   - **Why**: one or two lines tying this move to buyer discovery and GEO citation share.
3. **Prompts worth tracking (10 to 20 exact prompts)**: a clean numbered list of 10 to 20 exact, neutral buyer prompts grouped by topic label, ready for review and future tracking.
4. **Grouped buyer-question table**: a Markdown table grouped by buyer-intent cluster, placing all `pick` rows at the top of each group or at the top of the table:

| Status | Intent Cluster | Primary Prompt | Variants | Mentioned / Own Cited | Top Cited Sources | Tracked |
| --- | --- | --- | --- | --- | --- | --- |

Mark recommended prompts with `pick` in the `Status` column; mark secondary or already-covered rows with `hold` or `tracked` and note why.
5. **How this report was made**: project name and domain, market (`locationCode`, `languageCode`), seed keywords researched, tools called, cache hit notes, models compared in `explore_prompt`, research date, and explicit methodology caveat stating that discovered questions come from DataForSEO's LLM Mentions dataset rather than logged ChatGPT user prompts and that raw AI search volume is intentionally omitted.

## Guardrails

- **Mandatory dataset caveat**: always state clearly that discovered questions come from DataForSEO's LLM Mentions dataset rather than logged ChatGPT user prompts. Never cite, estimate, or fabricate raw AI search volume; describe ranking strictly as relative demand ordering.
- **Research-only boundary and setup-seeding consent**: never add shortlisted prompts to a tracker, modify existing schedules, or start immediate paid answer collection runs inside this skill. If no tracker exists yet and both `business_overview` and `competitors` are already populated, `complete_ai_research_setup` seeds an initial enabled weekly ChatGPT tracker (up to 3 topics / 15 prompts on a recurring weekly schedule, with no immediate baseline run): always disclose that side effect and obtain explicit user confirmation before calling `complete_ai_research_setup`, or skip it in favor of manual seed keywords whenever the user wants zero tracker state created. Recommend `ai-visibility-audit` when the user is ready to edit tracked prompts, price runs, and audit live tracking.
- Keep shortlisted prompts neutral and unbranded unless the user explicitly asks to study branded comparison questions, so future tracking measures true category discovery.
- Gloss GEO terms the first time they appear (for example, "fan-out queries (background web searches an AI model runs before writing its answer)", "citation gap (prompts where AI cites competitors or third-party reviews instead of your domain)").
- Keep paid calls focused: research 3 to 5 strong seeds and spot-check 2 to 4 priority prompts with `explore_prompt` rather than running dozens of live model comparisons.
- Confirm every state-mutating call before executing it: `update_project_context`, `update_ai_research_keywords` (when supplying `add` or `remove`), and `complete_ai_research_setup` (disclosing its weekly seeded-tracker side effect when no tracker exists and `business_overview` + `competitors` are already complete).
- Write in a calm, analytical voice built for growth, marketing, and SEO teams, using pure GEO terminology; skip hype and consumer-marketing advice.
