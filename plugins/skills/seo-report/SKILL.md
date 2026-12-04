---
name: seo-report
description: "Deliver finished SEO and GEO analysis as a saved, sandboxed single-file HTML report in Quasarank: check existing reports, follow a named template when asked, save it with save_report, optionally turn on a local loopback revocable link, and reply with the link and a short verdict."
---

# Quasarank SEO & GEO Report

## Goal

Be the one delivery channel for every Quasarank analysis skill. When a keyword, competitor, link, audit, or AI visibility analysis is finished and the user wants something to keep, revisit, or pass to a teammate, turn it into a single self-contained HTML report saved in the project, so it lives in the local Quasarank workbench instead of scrolling away in chat.

Use this skill when the user asks to "save this as a report", "make a monthly summary", "write this up for the team", or follows a named report template. The analysis itself comes from the workflow skill that produced it (`keyword-research`, `keyword-clustering`, `competitive-landscape`, `competitor-analysis`, `link-prospecting`, `seo-audit`, `ai-visibility-audit`, and so on); this skill packages and delivers it.

## Project context

- Resolve the project with `list_projects`; if several could match, ask which one.
- Call `get_project_context` and read `business_overview`, `current_goal`, `positioning`, and `writing_preferences`. Write the report in the voice and terminology the team asked for, and frame findings against `current_goal`.
- Every number in the report must come from Quasarank tool output gathered in this session or from the producing skill's results. If the evidence is not in hand yet, run the matching workflow skill first instead of writing from memory.
- When the report is saved, append a one-line entry with `update_project_context` (`{ appendResearchLog: { summary } }`), naming the report title and its headline verdict.

## Quasarank MCP tools

- `list_projects`, `get_project_context`, `update_project_context`: resolve the `projectId`, read voice and goals, and log the delivered report. Uses no credits.
- `list_reports`: list saved reports, most recently updated first, with metadata and a 300-character summary preview (never the HTML). Page with `limit` and `offset`. Uses no credits.
- `get_report`: read one report's metadata, full summary, sharing state, and links; pass `includeHtml: true` only when you need the stored document, for example to revise it. Uses no credits.
- `list_report_templates`: list the built-in starter templates plus up to 10 project templates, each with its writing instructions and `templateId`. Uses no credits.
- `save_report`: save `title` (1 to 160 characters, unique per project), `summary` (1 to 2,000 characters of Markdown shown in report lists), and `html` (one complete document). Pass `skill` with the producing skill's slug and `templateId` when a template was followed. Omit `reportId` to create a report; pass an existing `reportId` to overwrite it in place. Returns the workbench `viewerUrl`. Uses no credits.
- `set_report_sharing`: turn a report's local loopback revocable link on (`public: true`) or off (`public: false`). Uses no credits.

## Workflow

1. **Confirm what to deliver.** Name the analysis being packaged, its audience (founder, marketing lead, agency client), and the period it covers. If no analysis exists yet in this session, route to the matching workflow skill first.
2. **Check for duplicates.** Call `list_reports` and scan titles and summary previews. If a report on the same topic and period already exists, ask whether to overwrite it (pass its `reportId` to `save_report`) or save a new one with a distinct title. Titles are unique per project, so never retry a rejected duplicate title blindly.
3. **Follow a template when asked.** When the user names a template or asks for a standard format, call `list_report_templates`, pick the matching template, follow its instructions section by section, and keep its `templateId` for `save_report`.
4. **Write the HTML document.** Build one complete, single-file HTML document that obeys the hygiene rules below. Lead with the verdict, then the 1 to 3 moves, then the supporting tables, then a short "How this report was made" section listing tools, dates, market, and blind spots.
5. **Save.** Call `save_report` with the title, a crisp Markdown `summary` (verdict plus the moves in one short paragraph or list), the `html`, the producing skill's slug as `skill`, and the `templateId` if any. If the call is rejected, read the error, fix the document, and save again.
6. **Share only when asked.** If the user wants to send the report to someone, call `set_report_sharing` with `public: true`. Explain that it is a local loopback revocable link: it opens without signing in, but only on this machine while Quasarank runs, and turning sharing off revokes it at once. For anyone outside this machine, tell the user to export a standalone file with `quasarank report export-html <report-id> --project <project-id> --output report.html` and send that file.
7. **Log and reply.** Append the research-log line, then reply with the result described in the output format below.

## HTML hygiene

- One self-contained file: inline all CSS in a single `<style>` block. Use no `<script>` tags, no event-handler attributes, and no iframes; reports are viewed in a sandbox that blocks scripts.
- Zero external requests: no remote stylesheets, web fonts, images, or tracking pixels. Use system font stacks, CSS-only bars or tables, and small inline SVG where a chart helps.
- Write the HTML as plain text, never inside a JavaScript template literal. An unescaped backtick character or `${` sequence truncates the output, and a document cut short is rejected. Literal backticks inside visible code samples are fine.
- The document must contain `<html` and end with `</html>`.
- Aim for under 80 KiB. The hard cap is 500 KiB, which is 512,000 UTF-8 bytes; trim long tables to the rows that support the moves rather than pasting every row.
- Use semantic headings, readable tables with a header row, and print-friendly colors with enough contrast. No emoji.

## Output format

Reply in chat with only:

1. **Report**: the report title and its workbench `viewerUrl` (plus the local loopback revocable link if sharing was turned on).
2. **Verdict**: one or two sentences stating the headline finding and the single most important move.
3. **Next**: one line offering either sharing, a revision, or the follow-up workflow skill.

Never paste the HTML or repeat the full report in chat; the saved report is the deliverable.

## Guardrails

- Never fabricate metrics, rankings, citations, or trends; mark anything unmeasured as unknown inside the report.
- Never overwrite an existing report without the user's confirmation, and never call `delete_report` unless the user explicitly asks.
- Turn on sharing only at the user's request, and describe it accurately as a local loopback revocable link, not an internet URL. Point to `quasarank report export-html <report-id> --project <project-id>` for external sharing.
- Keep secrets, tokens, and personal contact details out of the report.
- Use GEO terminology for AI search visibility, and keep the framing on the user's buyers, pipeline, and revenue outcomes.
- Keep the voice calm and evidence-first, matching `writing_preferences`; skip hype and filler.
