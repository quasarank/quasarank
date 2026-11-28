-- +goose Up

-- 1. Projects registry (single-workspace local project registry;
--    indexnow_key is intentionally omitted here and added in migration 00004).
CREATE TABLE public.projects (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name                 TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 120),
    brand_name           TEXT NULL CHECK (brand_name IS NULL OR char_length(btrim(brand_name)) BETWEEN 1 AND 120),
    domain               TEXT NULL CHECK (domain IS NULL OR char_length(btrim(domain)) BETWEEN 1 AND 255),
    default_country      TEXT NOT NULL DEFAULT 'US' CHECK (default_country ~ '^[A-Z]{2}$'),
    location_code        INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    default_language     TEXT NOT NULL DEFAULT 'en' CHECK (char_length(btrim(default_language)) BETWEEN 2 AND 10),
    ai_research_keywords TEXT NULL,
    archived_at          TIMESTAMPTZ NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Guards the auto-created ("Default", domain IS NULL) singleton race on cold start
-- without preventing multiple manually created projects with arbitrary names/domains.
CREATE UNIQUE INDEX projects_one_active_default_idx
    ON public.projects ((1))
    WHERE name = 'Default' AND domain IS NULL AND archived_at IS NULL;

CREATE INDEX projects_active_created_idx
    ON public.projects (created_at DESC, id DESC)
    WHERE archived_at IS NULL;

CREATE INDEX projects_archived_idx
    ON public.projects (archived_at DESC, id DESC)
    WHERE archived_at IS NOT NULL;

-- 2. Concurrent refresh deduplication lock table (replaces Cloudflare KV fencing locks).
CREATE TABLE public.data_refresh_claims (
    claim_key       TEXT PRIMARY KEY CHECK (char_length(btrim(claim_key)) BETWEEN 1 AND 255),
    project_id      UUID NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    fence_token     UUID NOT NULL,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX data_refresh_claims_project_idx
    ON public.data_refresh_claims (project_id)
    WHERE project_id IS NOT NULL;

CREATE INDEX data_refresh_claims_expiry_idx
    ON public.data_refresh_claims (next_attempt_at ASC);

-- 3. Recurring schedule definitions (defined before jobs so jobs.schedule_id FK resolves).
CREATE TABLE public.schedules (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id       UUID NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    name             TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 120),
    job_type         TEXT NOT NULL CHECK (char_length(btrim(job_type)) BETWEEN 1 AND 80),
    payload_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    schedule_kind    TEXT NOT NULL CHECK (schedule_kind IN ('cron', 'interval')),
    cron_expr        TEXT NULL,
    interval_seconds INTEGER NULL CHECK (interval_seconds IS NULL OR interval_seconds >= 60),
    timezone         TEXT NOT NULL DEFAULT 'UTC' CHECK (char_length(btrim(timezone)) BETWEEN 1 AND 64),
    enabled          BOOLEAN NOT NULL DEFAULT TRUE,
    misfire_policy   TEXT NOT NULL DEFAULT 'coalesce_one' CHECK (misfire_policy IN ('coalesce_one', 'skip')),
    next_run_at      TIMESTAMPTZ NOT NULL,
    last_run_at      TIMESTAMPTZ NULL,
    last_job_id      UUID NULL,
    last_skip_reason TEXT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (
        (schedule_kind = 'cron'     AND cron_expr IS NOT NULL AND interval_seconds IS NULL) OR
        (schedule_kind = 'interval' AND interval_seconds IS NOT NULL AND cron_expr IS NULL)
    )
);

CREATE INDEX schedules_due_idx
    ON public.schedules (next_run_at ASC)
    WHERE enabled = TRUE;

CREATE INDEX schedules_project_idx
    ON public.schedules (project_id)
    WHERE project_id IS NOT NULL;

CREATE UNIQUE INDEX schedules_system_unique_name_idx
    ON public.schedules (name)
    WHERE project_id IS NULL;

-- 4. Durable async job state machine table (replaces Cloudflare Workflows).
CREATE TABLE public.jobs (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id          UUID NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    schedule_id         UUID NULL REFERENCES public.schedules(id) ON DELETE SET NULL,
    job_type            TEXT NOT NULL CHECK (char_length(btrim(job_type)) BETWEEN 1 AND 80),
    status              TEXT NOT NULL DEFAULT 'queued'
                        CHECK (status IN (
                            'queued', 'running', 'sleeping', 'finalizing',
                            'completed', 'partial', 'failed', 'cancelled'
                        )),
    priority            SMALLINT NOT NULL DEFAULT 0,
    payload_json        JSONB NOT NULL DEFAULT '{}'::jsonb,
    checkpoint_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    progress_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    result_summary_json JSONB NULL,
    error_code          TEXT NULL,
    error_message       TEXT NULL,
    lease_owner         TEXT NULL,
    lease_expires_at    TIMESTAMPTZ NULL,
    next_poll_at        TIMESTAMPTZ NULL,
    attempt_count       INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts        INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts >= 1),
    cancel_requested_at TIMESTAMPTZ NULL,
    started_at          TIMESTAMPTZ NULL,
    finished_at         TIMESTAMPTZ NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (
        (status IN ('running', 'finalizing') AND lease_owner IS NOT NULL AND lease_expires_at IS NOT NULL) OR
        (status NOT IN ('running', 'finalizing') AND lease_owner IS NULL AND lease_expires_at IS NULL)
    ),
    CHECK (status <> 'sleeping' OR next_poll_at IS NOT NULL),
    CHECK (
        (status IN ('completed', 'partial', 'failed', 'cancelled') AND finished_at IS NOT NULL) OR
        (status NOT IN ('completed', 'partial', 'failed', 'cancelled') AND finished_at IS NULL)
    )
);

CREATE INDEX jobs_claimable_idx
    ON public.jobs (status, next_poll_at ASC NULLS FIRST, priority DESC, created_at ASC)
    WHERE status IN ('queued', 'sleeping');

CREATE INDEX jobs_stale_lease_idx
    ON public.jobs (lease_expires_at ASC)
    WHERE status IN ('running', 'finalizing');

CREATE INDEX jobs_project_created_idx
    ON public.jobs (project_id, created_at DESC)
    WHERE project_id IS NOT NULL;

CREATE INDEX jobs_type_status_created_idx
    ON public.jobs (job_type, status, created_at DESC);

CREATE INDEX jobs_schedule_active_idx
    ON public.jobs (schedule_id, status)
    WHERE schedule_id IS NOT NULL AND status IN ('queued', 'running', 'sleeping', 'finalizing');

-- 5. Idempotent per-step ledger guarding against duplicate paid upstream submissions.
CREATE TABLE public.job_steps (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    job_id        UUID NOT NULL REFERENCES public.jobs(id) ON DELETE CASCADE,
    step_key      TEXT NOT NULL CHECK (char_length(btrim(step_key)) BETWEEN 1 AND 200),
    step_kind     TEXT NOT NULL DEFAULT 'general'
                  CHECK (step_kind IN ('general', 'paid_submission', 'poll', 'finalize')),
    status        TEXT NOT NULL DEFAULT 'running'
                  CHECK (status IN ('running', 'completed', 'failed', 'skipped')),
    attempts      INTEGER NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    max_retries   INTEGER NOT NULL DEFAULT 3 CHECK (max_retries >= 0),
    output_json   JSONB NULL,
    error_message TEXT NULL,
    started_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at   TIMESTAMPTZ NULL,
    CONSTRAINT job_steps_job_step_key_unique UNIQUE (job_id, step_key),
    CHECK (step_kind <> 'paid_submission' OR max_retries = 0)
);

CREATE INDEX job_steps_job_started_idx
    ON public.job_steps (job_id, started_at ASC);

-- 6. Project context prose sections (4 typed canonical keys + custom:<slug> sections).
CREATE TABLE public.project_context_sections (
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    key        TEXT NOT NULL
               CHECK (
                   key IN ('business_overview', 'current_goal', 'positioning', 'writing_preferences')
                   OR key ~ '^custom:[a-z0-9]+(?:-[a-z0-9]+)*$'
               )
               CHECK (char_length(key) <= 67),
    title      TEXT NULL CHECK (title IS NULL OR char_length(btrim(title)) BETWEEN 1 AND 120),
    content    TEXT NOT NULL CHECK (char_length(content) BETWEEN 1 AND 4000),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    PRIMARY KEY (project_id, key)
);

-- 7. Project competitors shortlist (normalized bare hostnames).
CREATE TABLE public.project_competitors (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    domain     TEXT NOT NULL CHECK (char_length(btrim(domain)) BETWEEN 1 AND 255),
    name       TEXT NULL CHECK (name IS NULL OR char_length(btrim(name)) BETWEEN 1 AND 120),
    notes      TEXT NULL CHECK (notes IS NULL OR char_length(notes) <= 500),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    CONSTRAINT project_competitors_project_domain_idx UNIQUE (project_id, domain)
);

-- 8. Curated project key pages shortlist (NOT full page inventory).
CREATE TABLE public.project_key_pages (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    url        TEXT NOT NULL CHECK (char_length(btrim(url)) BETWEEN 1 AND 2048),
    role       TEXT NOT NULL DEFAULT 'other' CHECK (role IN ('hub', 'spoke', 'money', 'other')),
    topic      TEXT NULL CHECK (topic IS NULL OR char_length(topic) <= 200),
    notes      TEXT NULL CHECK (notes IS NULL OR char_length(notes) <= 500),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    CONSTRAINT project_key_pages_project_url_idx UNIQUE (project_id, url)
);

-- 9. 90-day rolling research log preventing duplicate paid research across surfaces.
CREATE TABLE public.project_research_log (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    entry_date DATE NOT NULL DEFAULT ((CURRENT_TIMESTAMP AT TIME ZONE 'UTC')::date),
    summary    TEXT NOT NULL CHECK (char_length(btrim(summary)) BETWEEN 1 AND 1000),
    created_by TEXT NOT NULL CHECK (created_by IN ('user', 'cli', 'sam', 'mcp')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX project_research_log_project_recency_idx
    ON public.project_research_log (project_id, created_at DESC, entry_date DESC, id DESC);

CREATE INDEX project_research_log_project_date_idx
    ON public.project_research_log (project_id, entry_date ASC);

-- Seed built-in daily maintenance schedule (idempotent via schedules_system_unique_name_idx).
INSERT INTO public.schedules (
    name, job_type, payload_json, schedule_kind, cron_expr,
    timezone, enabled, misfire_policy, next_run_at
)
VALUES (
    'system_daily_maintenance',
    'maintenance_prune',
    '{}'::jsonb,
    'cron',
    '0 3 * * *',
    'UTC',
    TRUE,
    'coalesce_one',
    date_trunc('day', NOW() AT TIME ZONE 'UTC') + INTERVAL '1 day 3 hours'
)
ON CONFLICT (name) WHERE project_id IS NULL DO NOTHING;

UPDATE public.lab_schema_meta SET schema_version = 2 WHERE id = 1;

-- +goose Down

UPDATE public.lab_schema_meta SET schema_version = 1 WHERE id = 1;

DROP TABLE IF EXISTS public.project_research_log;
DROP TABLE IF EXISTS public.project_key_pages;
DROP TABLE IF EXISTS public.project_competitors;
DROP TABLE IF EXISTS public.project_context_sections;
DROP TABLE IF EXISTS public.job_steps;
DROP TABLE IF EXISTS public.jobs;
DROP TABLE IF EXISTS public.schedules;
DROP TABLE IF EXISTS public.data_refresh_claims;
DROP TABLE IF EXISTS public.projects;
