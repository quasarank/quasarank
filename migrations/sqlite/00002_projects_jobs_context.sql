-- +goose Up

-- 1. Projects registry (single-workspace local project registry;
--    indexnow_key is intentionally omitted here and added in migration 00004).
CREATE TABLE projects (
    id                   TEXT PRIMARY KEY NOT NULL
                         CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    name                 TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 120),
    brand_name           TEXT NULL CHECK (brand_name IS NULL OR length(trim(brand_name)) BETWEEN 1 AND 120),
    domain               TEXT NULL CHECK (domain IS NULL OR length(trim(domain)) BETWEEN 1 AND 255),
    default_country      TEXT NOT NULL DEFAULT 'US' CHECK (length(default_country) = 2 AND default_country GLOB '[A-Z][A-Z]'),
    location_code        INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    default_language     TEXT NOT NULL DEFAULT 'en' CHECK (length(trim(default_language)) BETWEEN 2 AND 10),
    ai_research_keywords TEXT NULL,
    archived_at          TEXT NULL,
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

-- Guards the auto-created ("Default", domain IS NULL) singleton race on cold start
-- without preventing multiple manually created projects with arbitrary names/domains.
CREATE UNIQUE INDEX projects_one_active_default_idx
    ON projects (name)
    WHERE name = 'Default' AND domain IS NULL AND archived_at IS NULL;

CREATE INDEX projects_active_created_idx
    ON projects (created_at DESC, id DESC)
    WHERE archived_at IS NULL;

CREATE INDEX projects_archived_idx
    ON projects (archived_at DESC, id DESC)
    WHERE archived_at IS NOT NULL;

-- 2. Concurrent refresh deduplication lock table.
CREATE TABLE data_refresh_claims (
    claim_key       TEXT PRIMARY KEY NOT NULL CHECK (length(trim(claim_key)) BETWEEN 1 AND 255),
    project_id      TEXT NULL REFERENCES projects(id) ON DELETE CASCADE,
    fence_token     TEXT NOT NULL
                    CHECK (length(fence_token) = 36 AND fence_token GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    next_attempt_at TEXT NOT NULL,
    created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE INDEX data_refresh_claims_project_idx
    ON data_refresh_claims (project_id)
    WHERE project_id IS NOT NULL;

CREATE INDEX data_refresh_claims_expiry_idx
    ON data_refresh_claims (next_attempt_at ASC);

-- 3. Recurring schedule definitions (defined before jobs so jobs.schedule_id FK resolves).
CREATE TABLE schedules (
    id               TEXT PRIMARY KEY NOT NULL
                     CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id       TEXT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name             TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 120),
    job_type         TEXT NOT NULL CHECK (length(trim(job_type)) BETWEEN 1 AND 80),
    payload_json     TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
    schedule_kind    TEXT NOT NULL CHECK (schedule_kind IN ('cron', 'interval')),
    cron_expr        TEXT NULL,
    interval_seconds INTEGER NULL CHECK (interval_seconds IS NULL OR interval_seconds >= 60),
    timezone         TEXT NOT NULL DEFAULT 'UTC' CHECK (length(trim(timezone)) BETWEEN 1 AND 64),
    enabled          INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    misfire_policy   TEXT NOT NULL DEFAULT 'coalesce_one' CHECK (misfire_policy IN ('coalesce_one', 'skip')),
    next_run_at      TEXT NOT NULL,
    last_run_at      TEXT NULL,
    last_job_id      TEXT NULL
                     CHECK (last_job_id IS NULL OR (length(last_job_id) = 36 AND last_job_id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]')),
    last_skip_reason TEXT NULL,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (
        (schedule_kind = 'cron'     AND cron_expr IS NOT NULL AND interval_seconds IS NULL) OR
        (schedule_kind = 'interval' AND interval_seconds IS NOT NULL AND cron_expr IS NULL)
    )
);

CREATE INDEX schedules_due_idx
    ON schedules (next_run_at ASC)
    WHERE enabled = 1;

CREATE INDEX schedules_project_idx
    ON schedules (project_id)
    WHERE project_id IS NOT NULL;

CREATE UNIQUE INDEX schedules_system_unique_name_idx
    ON schedules (name)
    WHERE project_id IS NULL;

-- 4. Durable async job state machine table.
CREATE TABLE jobs (
    id                  TEXT PRIMARY KEY NOT NULL
                        CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id          TEXT NULL REFERENCES projects(id) ON DELETE CASCADE,
    schedule_id         TEXT NULL REFERENCES schedules(id) ON DELETE SET NULL,
    job_type            TEXT NOT NULL CHECK (length(trim(job_type)) BETWEEN 1 AND 80),
    status              TEXT NOT NULL DEFAULT 'queued'
                        CHECK (status IN (
                            'queued', 'running', 'sleeping', 'finalizing',
                            'completed', 'partial', 'failed', 'cancelled'
                        )),
    priority            INTEGER NOT NULL DEFAULT 0,
    payload_json        TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
    checkpoint_json     TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(checkpoint_json)),
    progress_json       TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(progress_json)),
    result_summary_json TEXT NULL CHECK (result_summary_json IS NULL OR json_valid(result_summary_json)),
    error_code          TEXT NULL,
    error_message       TEXT NULL,
    lease_owner         TEXT NULL,
    lease_expires_at    TEXT NULL,
    next_poll_at        TEXT NULL,
    attempt_count       INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts        INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts >= 1),
    cancel_requested_at TEXT NULL,
    started_at          TEXT NULL,
    finished_at         TEXT NULL,
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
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
    ON jobs (status, next_poll_at ASC, priority DESC, created_at ASC)
    WHERE status IN ('queued', 'sleeping');

CREATE INDEX jobs_stale_lease_idx
    ON jobs (lease_expires_at ASC)
    WHERE status IN ('running', 'finalizing');

CREATE INDEX jobs_project_created_idx
    ON jobs (project_id, created_at DESC)
    WHERE project_id IS NOT NULL;

CREATE INDEX jobs_type_status_created_idx
    ON jobs (job_type, status, created_at DESC);

CREATE INDEX jobs_schedule_active_idx
    ON jobs (schedule_id, status)
    WHERE schedule_id IS NOT NULL AND status IN ('queued', 'running', 'sleeping', 'finalizing');

-- 5. Idempotent per-step ledger guarding against duplicate paid upstream submissions.
CREATE TABLE job_steps (
    id            TEXT PRIMARY KEY NOT NULL
                  CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    job_id        TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    step_key      TEXT NOT NULL CHECK (length(trim(step_key)) BETWEEN 1 AND 200),
    step_kind     TEXT NOT NULL DEFAULT 'general'
                  CHECK (step_kind IN ('general', 'paid_submission', 'poll', 'finalize')),
    status        TEXT NOT NULL DEFAULT 'running'
                  CHECK (status IN ('running', 'completed', 'failed', 'skipped')),
    attempts      INTEGER NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    max_retries   INTEGER NOT NULL DEFAULT 3 CHECK (max_retries >= 0),
    output_json   TEXT NULL CHECK (output_json IS NULL OR json_valid(output_json)),
    error_message TEXT NULL,
    started_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    finished_at   TEXT NULL,
    CONSTRAINT job_steps_job_step_key_unique UNIQUE (job_id, step_key),
    CHECK (step_kind <> 'paid_submission' OR max_retries = 0)
);

CREATE INDEX job_steps_job_started_idx
    ON job_steps (job_id, started_at ASC);

-- 6. Project context prose sections (4 typed canonical keys + custom:<slug> sections).
CREATE TABLE project_context_sections (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    key        TEXT NOT NULL
               CHECK (
                   key IN ('business_overview', 'current_goal', 'positioning', 'writing_preferences')
                   OR (
                       key GLOB 'custom:[a-z0-9]*'
                       AND key NOT GLOB 'custom:*[^a-z0-9-]*'
                       AND key NOT GLOB 'custom:-*'
                       AND key NOT GLOB '*-'
                       AND instr(key, '--') = 0
                   )
               )
               CHECK (length(key) <= 67),
    title      TEXT NULL CHECK (title IS NULL OR length(trim(title)) BETWEEN 1 AND 120),
    content    TEXT NOT NULL CHECK (length(content) BETWEEN 1 AND 4000),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    PRIMARY KEY (project_id, key)
);

-- 7. Project competitors shortlist (normalized bare hostnames).
CREATE TABLE project_competitors (
    id         TEXT PRIMARY KEY NOT NULL
               CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    domain     TEXT NOT NULL CHECK (length(trim(domain)) BETWEEN 1 AND 255),
    name       TEXT NULL CHECK (name IS NULL OR length(trim(name)) BETWEEN 1 AND 120),
    notes      TEXT NULL CHECK (notes IS NULL OR length(notes) <= 500),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    CONSTRAINT project_competitors_project_domain_idx UNIQUE (project_id, domain)
);

-- 8. Curated project key pages shortlist (NOT full page inventory).
CREATE TABLE project_key_pages (
    id         TEXT PRIMARY KEY NOT NULL
               CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    url        TEXT NOT NULL CHECK (length(trim(url)) BETWEEN 1 AND 2048),
    role       TEXT NOT NULL DEFAULT 'other' CHECK (role IN ('hub', 'spoke', 'money', 'other')),
    topic      TEXT NULL CHECK (topic IS NULL OR length(topic) <= 200),
    notes      TEXT NULL CHECK (notes IS NULL OR length(notes) <= 500),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_by TEXT NOT NULL CHECK (updated_by IN ('user', 'cli', 'sam', 'mcp')),
    CONSTRAINT project_key_pages_project_url_idx UNIQUE (project_id, url)
);

-- 9. 90-day rolling research log preventing duplicate paid research across surfaces.
CREATE TABLE project_research_log (
    id         TEXT PRIMARY KEY NOT NULL
               CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    entry_date TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d', 'now')),
    summary    TEXT NOT NULL CHECK (length(trim(summary)) BETWEEN 1 AND 1000),
    created_by TEXT NOT NULL CHECK (created_by IN ('user', 'cli', 'sam', 'mcp')),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE INDEX project_research_log_project_recency_idx
    ON project_research_log (project_id, created_at DESC, entry_date DESC, id DESC);

CREATE INDEX project_research_log_project_date_idx
    ON project_research_log (project_id, entry_date ASC);

-- Seed built-in daily maintenance schedule (idempotent via schedules_system_unique_name_idx).
INSERT INTO schedules (
    id, name, job_type, payload_json, schedule_kind, cron_expr,
    timezone, enabled, misfire_policy, next_run_at
)
VALUES (
    '00000000-0000-4000-8000-000000000001',
    'system_daily_maintenance',
    'maintenance_prune',
    '{}',
    'cron',
    '0 3 * * *',
    'UTC',
    1,
    'coalesce_one',
    strftime('%Y-%m-%dT03:00:00.000000000Z', 'now', '+1 day')
)
ON CONFLICT (name) WHERE project_id IS NULL DO NOTHING;

UPDATE lab_schema_meta SET schema_version = 2 WHERE id = 1;

-- +goose Down

UPDATE lab_schema_meta SET schema_version = 1 WHERE id = 1;

DROP TABLE IF EXISTS project_research_log;
DROP TABLE IF EXISTS project_key_pages;
DROP TABLE IF EXISTS project_competitors;
DROP TABLE IF EXISTS project_context_sections;
DROP TABLE IF EXISTS job_steps;
DROP TABLE IF EXISTS jobs;
DROP TABLE IF EXISTS schedules;
DROP TABLE IF EXISTS data_refresh_claims;
DROP TABLE IF EXISTS projects;
