-- +goose Up

-- 1. Reusable report templates (project_id IS NULL => built-in global template;
--    project_id IS NOT NULL => user-managed project template, capped at 10 per project).
CREATE TABLE public.report_templates (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id    UUID NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    name          TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 120),
    description   TEXT NOT NULL CHECK (char_length(btrim(description)) BETWEEN 1 AND 300),
    instructions  TEXT NOT NULL DEFAULT '' CHECK (char_length(instructions) <= 10000),
    html_template TEXT NOT NULL CHECK (char_length(btrim(html_template)) BETWEEN 1 AND 65536),
    created_by    TEXT NOT NULL DEFAULT 'system' CHECK (created_by IN ('system', 'user', 'agent', 'mcp')),
    is_builtin    BOOLEAN NOT NULL DEFAULT FALSE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (
        (is_builtin = TRUE  AND project_id IS NULL) OR
        (is_builtin = FALSE AND project_id IS NOT NULL)
    )
);

CREATE UNIQUE INDEX report_templates_builtin_name_uidx
    ON public.report_templates (lower(btrim(name)))
    WHERE project_id IS NULL;

CREATE UNIQUE INDEX report_templates_project_name_uidx
    ON public.report_templates (project_id, lower(btrim(name)))
    WHERE project_id IS NOT NULL;

CREATE INDEX report_templates_project_updated_idx
    ON public.report_templates (project_id, updated_at DESC, id DESC)
    WHERE project_id IS NOT NULL;

-- 2. Self-contained HTML reports (500 KiB = 512,000 UTF-8 bytes max; explicit size_bytes;
--    retrievable encrypted local loopback share link via share_token_hash + share_token_enc).
CREATE TABLE public.reports (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id       UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    title            TEXT NOT NULL CHECK (char_length(btrim(title)) BETWEEN 1 AND 160),
    description      TEXT NOT NULL DEFAULT '' CHECK (char_length(description) <= 2500),
    html             TEXT NOT NULL CHECK (octet_length(html) > 0 AND octet_length(html) <= 512000),
    size_bytes       INTEGER NOT NULL CHECK (size_bytes > 0 AND size_bytes <= 512000),
    skill            TEXT NULL CHECK (skill IS NULL OR char_length(btrim(skill)) BETWEEN 1 AND 64),
    template_id      UUID NULL REFERENCES public.report_templates(id) ON DELETE SET NULL,
    created_by       TEXT NOT NULL DEFAULT 'user' CHECK (created_by IN ('user', 'agent', 'mcp')),
    share_token_hash TEXT NULL UNIQUE CHECK (share_token_hash IS NULL OR share_token_hash ~ '^[0-9a-f]{64}$'),
    share_token_enc  TEXT NULL CHECK (share_token_enc IS NULL OR share_token_enc LIKE 'enc:v1:%'),
    shared_at        TIMESTAMPTZ NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (size_bytes = octet_length(html)),
    CHECK ((share_token_hash IS NULL) = (share_token_enc IS NULL)),
    CHECK (
        (share_token_hash IS NULL     AND shared_at IS NULL) OR
        (share_token_hash IS NOT NULL AND shared_at IS NOT NULL)
    )
);

CREATE UNIQUE INDEX reports_project_title_uidx
    ON public.reports (project_id, lower(btrim(title)));

CREATE INDEX reports_project_updated_idx
    ON public.reports (project_id, updated_at DESC, id DESC);

CREATE INDEX reports_template_idx
    ON public.reports (template_id)
    WHERE template_id IS NOT NULL;

-- 3. Read-only live widget embeds (token_hash stores SHA-256 hex digest of the raw 192-bit token).
CREATE TABLE public.project_embeds (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id  UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    widget_type TEXT NOT NULL CHECK (widget_type IN (
        'serp_results',
        'search_console_performance',
        'rank_overview'
    )),
    title       TEXT NOT NULL CHECK (char_length(btrim(title)) BETWEEN 1 AND 120),
    token_hash  TEXT NOT NULL UNIQUE CHECK (token_hash ~ '^[0-9a-f]{64}$'),
    config_json JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(config_json) = 'object'),
    revoked_at  TIMESTAMPTZ NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX project_embeds_project_created_idx
    ON public.project_embeds (project_id, created_at DESC, id DESC);

CREATE INDEX project_embeds_active_token_idx
    ON public.project_embeds (token_hash)
    WHERE revoked_at IS NULL;

-- Seed 3 idempotent built-in print-safe B2B SaaS SEO & GEO HTML starter templates
-- with deterministic UUIDs matching SQLite (zero scripts, zero external URLs).
INSERT INTO public.report_templates (id, project_id, name, description, instructions, html_template, created_by, is_builtin)
VALUES
(
    '00000000-0000-4000-8000-000000000001',
    NULL,
    'Executive B2B SEO/GEO Brief',
    'High-level B2B organic and AI search KPI scorecard, top wins, and prioritized next actions for leadership.',
    'Lead with a single executive verdict sentence, summarize top 3 organic search and AI visibility KPIs (including B2B Key Events) with period-over-period context, and close with 1-3 prioritized next actions.',
    '<!doctype html><html lang="en"><head><meta charset="utf-8"><title>{{title}}</title><style>:root{--accent:#2563eb}body{font:15px/1.6 system-ui,sans-serif;max-width:860px;margin:32px auto;padding:0 20px;color:#0f172a}h1{border-bottom:2px solid var(--accent);padding-bottom:8px}section{margin:24px 0}details{border:1px solid #e2e8f0;border-radius:8px;padding:12px 16px}@media print{body{margin:0;max-width:none}}</style></head><body><h1>{{title}}</h1><section><h2>Executive Verdict</h2><p>{{summary}}</p></section><section><h2>Key Metrics</h2></section><details><summary>Methodology &amp; Evidence Appendix</summary></details></body></html>',
    'system',
    TRUE
),
(
    '00000000-0000-4000-8000-000000000002',
    NULL,
    'Technical Audit Action Plan',
    'Prioritized critical/warning crawl defects, affected URLs, and remediation checklist.',
    'Group defects by business impact, prioritize critical indexability or rendering blockers first, list concrete affected URLs, and keep raw crawl evidence in collapsible details.',
    '<!doctype html><html lang="en"><head><meta charset="utf-8"><title>{{title}}</title><style>:root{--accent:#dc2626}body{font:15px/1.6 system-ui,sans-serif;max-width:900px;margin:32px auto;padding:0 20px;color:#0f172a}h1{border-bottom:2px solid var(--accent);padding-bottom:8px}table{width:100%;border-collapse:collapse;margin:16px 0}th,td{border:1px solid #e2e8f0;padding:8px 10px;text-align:left}@media print{body{margin:0;max-width:none}}</style></head><body><h1>{{title}}</h1><section><h2>Critical Issues</h2></section><section><h2>Remediation Plan</h2></section><details><summary>Crawled Page Evidence</summary></details></body></html>',
    'system',
    TRUE
),
(
    '00000000-0000-4000-8000-000000000003',
    NULL,
    'AI Visibility & Citation Scorecard',
    'AI search mention and citation rates per engine, prompt coverage, and cited competitor domains.',
    'Summarize mention and citation rates per tracked AI engine, state period-over-period change only when coverage is comparable, list the most-cited competitor domains, and close with 1-3 prioritized content or citation actions.',
    '<!doctype html><html lang="en"><head><meta charset="utf-8"><title>{{title}}</title><style>:root{--accent:#16a34a}body{font:15px/1.6 system-ui,sans-serif;max-width:960px;margin:32px auto;padding:0 20px;color:#0f172a}h1{border-bottom:2px solid var(--accent);padding-bottom:8px}table{width:100%;border-collapse:collapse;margin:16px 0}th,td{border:1px solid #e2e8f0;padding:8px 10px;text-align:left}@media print{body{margin:0;max-width:none}}</style></head><body><h1>{{title}}</h1><section><h2>Visibility Summary</h2><p>{{summary}}</p></section><section><h2>Mention &amp; Citation Rates by Engine</h2></section><details><summary>Prompt Coverage &amp; Evidence</summary></details></body></html>',
    'system',
    TRUE
)
ON CONFLICT (lower(btrim(name))) WHERE project_id IS NULL DO NOTHING;

-- +goose Down

DROP TABLE IF EXISTS public.project_embeds;
DROP TABLE IF EXISTS public.reports;
DROP TABLE IF EXISTS public.report_templates;
