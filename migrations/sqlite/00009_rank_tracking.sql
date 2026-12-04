-- +goose Up

-- 1. Rank tracking configurations (unqualified SQLite tables matching PostgreSQL parity).
CREATE TABLE IF NOT EXISTS rank_tracking_configs (
    id                     TEXT PRIMARY KEY NOT NULL
                           CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id             TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    domain                 TEXT NOT NULL CHECK (length(trim(domain)) BETWEEN 1 AND 255),
    country_code           TEXT NOT NULL DEFAULT 'US' CHECK (length(country_code) = 2 AND country_code GLOB '[A-Z][A-Z]'),
    location_code          INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code          TEXT NOT NULL DEFAULT 'en' CHECK (length(trim(language_code)) BETWEEN 2 AND 10),
    location_name          TEXT CHECK (location_name IS NULL OR length(trim(location_name)) BETWEEN 1 AND 200),
    devices                TEXT NOT NULL DEFAULT 'both' CHECK (devices IN ('both', 'desktop', 'mobile')),
    serp_depth             INTEGER NOT NULL DEFAULT 20 CHECK (serp_depth BETWEEN 10 AND 100 AND serp_depth % 10 = 0),
    schedule_interval      TEXT NOT NULL DEFAULT 'manual' CHECK (schedule_interval IN ('manual', 'daily', 'weekly', 'monthly')),
    schedule_id            TEXT REFERENCES schedules(id) ON DELETE SET NULL,
    schedule_timezone      TEXT NOT NULL DEFAULT 'UTC' CHECK (length(trim(schedule_timezone)) BETWEEN 1 AND 64),
    is_active              INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
    last_successful_run_at TEXT,
    next_check_at          TEXT,
    last_skip_reason       TEXT CHECK (
        last_skip_reason IS NULL OR last_skip_reason IN ('no_keywords', 'budget_exceeded', 'active_job_in_flight')
    ),
    created_at             TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at             TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE INDEX IF NOT EXISTS rank_tracking_configs_project_active_created_idx
    ON rank_tracking_configs (project_id, is_active, created_at ASC);

CREATE UNIQUE INDEX IF NOT EXISTS rank_tracking_configs_national_idx
    ON rank_tracking_configs (project_id, domain, location_code, language_code)
    WHERE location_name IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS rank_tracking_configs_subnational_idx
    ON rank_tracking_configs (project_id, domain, location_code, language_code, location_name)
    WHERE location_name IS NOT NULL;

CREATE INDEX IF NOT EXISTS rank_tracking_configs_schedule_idx
    ON rank_tracking_configs (schedule_id)
    WHERE schedule_id IS NOT NULL;

-- 2. Tracked keywords per rank tracking configuration.
CREATE TABLE IF NOT EXISTS rank_tracking_keywords (
    id                 TEXT PRIMARY KEY NOT NULL
                       CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    config_id          TEXT NOT NULL REFERENCES rank_tracking_configs(id) ON DELETE CASCADE,
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    keyword            TEXT NOT NULL CHECK (length(trim(keyword)) BETWEEN 1 AND 200),
    match_case         INTEGER NOT NULL DEFAULT 0 CHECK (match_case IN (0, 1)),
    search_volume      INTEGER CHECK (search_volume IS NULL OR search_volume >= 0),
    keyword_difficulty INTEGER CHECK (keyword_difficulty IS NULL OR keyword_difficulty BETWEEN 0 AND 100),
    cpc                REAL CHECK (cpc IS NULL OR cpc >= 0),
    metrics_fetched_at TEXT,
    pinned_at          TEXT,
    created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS rank_tracking_keywords_config_keyword_idx
    ON rank_tracking_keywords (config_id, keyword);

CREATE INDEX IF NOT EXISTS rank_tracking_keywords_config_pinned_created_idx
    ON rank_tracking_keywords (config_id, pinned_at DESC, created_at ASC);

CREATE INDEX IF NOT EXISTS rank_tracking_keywords_project_idx
    ON rank_tracking_keywords (project_id);

-- 3. Individual rank check execution runs (manual or scheduled).
CREATE TABLE IF NOT EXISTS rank_check_runs (
    id                 TEXT PRIMARY KEY NOT NULL
                       CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    config_id          TEXT NOT NULL REFERENCES rank_tracking_configs(id) ON DELETE CASCADE,
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    job_id             TEXT REFERENCES jobs(id) ON DELETE SET NULL,
    trigger            TEXT NOT NULL DEFAULT 'manual' CHECK (trigger IN ('manual', 'scheduled')),
    status             TEXT NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending', 'running', 'completed', 'partial', 'failed', 'cancelled')),
    keywords_total     INTEGER NOT NULL DEFAULT 0 CHECK (keywords_total >= 0),
    keywords_checked   INTEGER NOT NULL DEFAULT 0 CHECK (keywords_checked >= 0),
    is_subset_run      INTEGER NOT NULL DEFAULT 0 CHECK (is_subset_run IN (0, 1)),
    estimated_cost_usd REAL NOT NULL DEFAULT 0 CHECK (estimated_cost_usd >= 0),
    actual_cost_usd    REAL NOT NULL DEFAULT 0 CHECK (actual_cost_usd >= 0),
    error_message      TEXT,
    started_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    completed_at       TEXT,
    CHECK (
        (status IN ('completed', 'partial', 'failed', 'cancelled') AND completed_at IS NOT NULL) OR
        (status IN ('pending', 'running') AND completed_at IS NULL)
    )
);

CREATE INDEX IF NOT EXISTS rank_check_runs_config_started_idx
    ON rank_check_runs (config_id, started_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS rank_check_runs_project_started_idx
    ON rank_check_runs (project_id, started_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS rank_check_runs_one_active_per_config_idx
    ON rank_check_runs (config_id)
    WHERE status IN ('pending', 'running');

-- 4. Historical rank snapshots (one row per run + keyword + device).
--    HARD INVARIANT: keyword_id intentionally has NO foreign key to rank_tracking_keywords(id)
--    so removing a tracked keyword never deletes or cascades its historical rank curve.
CREATE TABLE IF NOT EXISTS rank_snapshots (
    id            TEXT PRIMARY KEY NOT NULL
                  CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    run_id        TEXT NOT NULL REFERENCES rank_check_runs(id) ON DELETE CASCADE,
    config_id     TEXT NOT NULL REFERENCES rank_tracking_configs(id) ON DELETE CASCADE,
    project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    keyword_id    TEXT NOT NULL
                  CHECK (length(keyword_id) = 36 AND keyword_id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    keyword       TEXT NOT NULL CHECK (length(trim(keyword)) BETWEEN 1 AND 200),
    device        TEXT NOT NULL CHECK (device IN ('desktop', 'mobile')),
    position      INTEGER CHECK (position IS NULL OR position >= 1),
    url           TEXT,
    serp_features TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(serp_features) AND json_type(serp_features) = 'array'),
    checked_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS rank_snapshots_run_keyword_device_idx
    ON rank_snapshots (run_id, keyword_id, device);

CREATE INDEX IF NOT EXISTS rank_snapshots_config_keyword_device_checked_idx
    ON rank_snapshots (config_id, keyword_id, device, checked_at DESC);

CREATE INDEX IF NOT EXISTS rank_snapshots_project_checked_idx
    ON rank_snapshots (project_id, checked_at DESC);

-- +goose Down

DROP TABLE IF EXISTS rank_snapshots;
DROP TABLE IF EXISTS rank_check_runs;
DROP TABLE IF EXISTS rank_tracking_keywords;
DROP TABLE IF EXISTS rank_tracking_configs;
