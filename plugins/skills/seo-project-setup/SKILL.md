---
name: seo-project-setup
description: "Interview the user about one website and save its scope, goals, positioning, writing preferences, competitors, and key pages into the Quasarank project's shared context."
---

# Quasarank Project Setup

## Goal

Capture what an agent needs to know about one website or SEO project, once, and store it in the Quasarank project context. Every other skill, the SAM assistant, and the user, through the Context view of the local workbench, read that context, so it outlives this session and this agent. This is an intake conversation, not an audit: keep it light and leave the user oriented rather than assigned homework.

Be friendly and practical. Ask questions in small batches of two or three, explain why an item matters only when that helps, and avoid jargon with beginners.

## Project context

The project context has four typed prose sections, plus curated lists and a research log:

- `business_overview`: what the business does, for whom, in which markets and languages, and the site's stage (new, established, migrating, recovering).
- `current_goal`: what the user wants from search, with a metric and a timeframe.
- `positioning`: audience, the problem solved, the differentiator, and claims the user wants defended.
- `writing_preferences`: voice, banned words, and topics to avoid.
- Competitors, key pages, custom sections, and the research log.

`get_project_context` returns all of this plus a `missingSections` list. Sections hold prose of up to about 4,000 characters each: summarize the answers in short, dense paragraphs rather than recording the conversation.

## Quasarank MCP tools

- `list_projects`: the connectivity check and the way to find the `projectId`. If it fails, the Quasarank MCP server is not connected: ask the user to start `quasarank mcp --stdio` through their client, or `quasarank web` for the local HTTP endpoint, and stop, because nothing can be saved without it.
- `create_project`: create the project when none matches (`name`, plus optional `domain`, `locationCode`, and `languageCode`).
- `get_project_context`: read what is already known and what is missing.
- `update_project_context`: apply an ordered batch of changes. This intake relies on these operations:
  - `{ section, content }` with section `business_overview`, `current_goal`, `positioning`, or `writing_preferences`;
  - `{ addCompetitors }` with rows of `{ domain, name?, notes? }`;
  - `{ addKeyPages }` with rows of `{ url, role, topic?, notes? }`, where `role` is `hub`, `spoke`, `money`, or `other`;
  - `{ customSection, title?, content }` for anything that fits no typed section, using a lowercase hyphenated slug such as `launch-plan`;
  - `{ appendResearchLog: { summary } }` when the session did research worth not repeating.

## Workflow

1. **Connect and resolve the project.** Call `list_projects`. Match the user's website to a project by domain. If several could match, ask which one. If none does, offer `create_project`. Do not run audits just to test the connection.
2. **Read what is there.** Call `get_project_context`. Summarize in a few lines what is already known and list the `missingSections`. Confirm or correct existing entries instead of asking again; earlier sessions or other skills may already have filled some of it.
3. **Scope.** Ask for the primary domain, other domains or subdomains, the main products, services, or categories, target countries and languages, the site's stage, and the publishing setup if it matters. Save the agreed result to `business_overview` right away.
4. **Goals.** Ask what the user wants from search: leads, signups, sales, audience, awareness, recovery, or better rankings for particular pages. Help turn a vague goal into a measurable one with a timeframe, then save it to `current_goal`.
5. **Positioning and voice.** Ask who the site is for, the pain it solves, why customers choose it, the best-fit and bad-fit customers, content that already converts, and topics to stay away from. Ask for any existing positioning notes they can share. Save to `positioning`, then ask about voice and banned words and save to `writing_preferences`.
6. **Competitors.** Record each rival or alternative the user mentioned as an `{ addCompetitors }` row, one domain per row, with a brief note explaining its relevance. Confirm the list before saving.
7. **Key pages.** Ask for, or propose from the site, the pages that matter most: money pages, topic hubs, and linkable assets such as studies, tools, or templates. Save 10 to 30 of them with `{ addKeyPages }`, each with a `role` and, where known, a `topic`. Pick the pages that matter; do not list the whole site.
8. **Anything else.** Put durable context that fits no typed section, such as a launch plan or a migration history, in a `{ customSection, title?, content }` entry.
9. **Recommend one next workflow.** Suggest exactly one:
   - `seo-audit` for a live site whose owner wants a prioritized list of technical fixes;
   - `seo-coach` when the user is new to SEO or unsure what to do next.

Save each step's answers as soon as the user agrees to them, so an interrupted session still leaves useful context behind.

## Output format

Finish with a checklist table:

| Step | Status | Notes | Next action |
| --- | --- | --- | --- |

Use one row per workflow step, with a status of done, partial, skipped, or blocked. Below the table, give a brief recap:

- Whether the MCP server answered, and which project is in use
- Domains covered
- The agreed goal
- A one-line positioning statement
- How many competitors were stored
- How many key pages were stored
- Context sections that are still empty
- The one workflow to run next

Close by pointing out that the local Quasarank workbench shows all of this under the project's Context view, where the user can review or change any entry.

## Guardrails

- Confirm facts with the user before saving them. Inferences from the site are welcome as proposals, but they are stored only once the user agrees.
- Writing a section replaces it. When a section already has text, merge the new answers into it instead of discarding what was there.
- Keep setup focused on context. Do not start a site audit or other research unless the user asks.
- When web reading is used for positioning, separate what a source says from what you inferred.
- Never store secrets, passwords, or access tokens in project context.
