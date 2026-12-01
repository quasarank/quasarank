-- +goose Up

CREATE TABLE IF NOT EXISTS ai_trackers (
    id                  TEXT PRIMARY KEY NOT NULL
                        CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id          TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    target_brand_name   TEXT CHECK (target_brand_name IS NULL OR length(trim(target_brand_name)) BETWEEN 1 AND 120),
    target_brand_domain TEXT CHECK (target_brand_domain IS NULL OR length(trim(target_brand_domain)) BETWEEN 1 AND 255),
    brand_aliases       TEXT NOT NULL DEFAULT '[]'
                        CHECK (json_valid(brand_aliases) AND json_type(brand_aliases) = 'array' AND json_array_length(brand_aliases) <= 20),
    competitors_json    TEXT NOT NULL DEFAULT '[]'
                        CHECK (json_valid(competitors_json) AND json_type(competitors_json) = 'array'),
    enabled             INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    active_engines      TEXT NOT NULL DEFAULT '["chatgpt", "gemini"]'
                        CHECK (json_valid(active_engines) AND json_type(active_engines) = 'array' AND json_array_length(active_engines) BETWEEN 1 AND 6),
    country_code        TEXT NOT NULL DEFAULT 'US' CHECK (length(country_code) = 2 AND country_code GLOB '[A-Z][A-Z]'),
    location_code       INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code       TEXT NOT NULL DEFAULT 'en' CHECK (length(trim(language_code)) BETWEEN 2 AND 10),
    schedule_interval   TEXT NOT NULL DEFAULT 'weekly' CHECK (schedule_interval IN ('daily', 'weekly', 'monthly')),
    schedule_id         TEXT REFERENCES schedules(id) ON DELETE SET NULL,
    next_check_at       TEXT,
    last_skip_reason    TEXT,
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_trackers_project_uidx
    ON ai_trackers (project_id);

CREATE INDEX IF NOT EXISTS ai_trackers_due_idx
    ON ai_trackers (enabled, next_check_at ASC)
    WHERE enabled = 1;

CREATE TABLE IF NOT EXISTS ai_prompts (
    id                 TEXT PRIMARY KEY NOT NULL
                       CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    tracker_id         TEXT NOT NULL REFERENCES ai_trackers(id) ON DELETE CASCADE,
    topic              TEXT NOT NULL DEFAULT 'General' CHECK (length(trim(topic)) BETWEEN 1 AND 100),
    text               TEXT NOT NULL CHECK (length(trim(text)) BETWEEN 1 AND 2000),
    paused             INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
    archived_at        TEXT,
    replaces_prompt_id TEXT REFERENCES ai_prompts(id) ON DELETE SET NULL,
    created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (replaces_prompt_id IS NULL OR replaces_prompt_id <> id)
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_prompts_tracker_active_text_uidx
    ON ai_prompts (tracker_id, text)
    WHERE archived_at IS NULL;

CREATE INDEX IF NOT EXISTS ai_prompts_tracker_archived_idx
    ON ai_prompts (tracker_id, archived_at ASC, topic ASC);

CREATE INDEX IF NOT EXISTS ai_prompts_project_topic_idx
    ON ai_prompts (project_id, topic ASC);

CREATE INDEX IF NOT EXISTS ai_prompts_replaces_idx
    ON ai_prompts (replaces_prompt_id)
    WHERE replaces_prompt_id IS NOT NULL;

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS ai_prompts_text_immutable_trg
BEFORE UPDATE OF text ON ai_prompts
FOR EACH ROW
WHEN NEW.text IS NOT OLD.text
BEGIN
    SELECT RAISE(ABORT, 'ai_prompts.text is immutable; set archived_at and insert a new row with replaces_prompt_id');
END;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS ai_runs (
    id                    TEXT PRIMARY KEY NOT NULL
                          CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id            TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    tracker_id            TEXT NOT NULL REFERENCES ai_trackers(id) ON DELETE CASCADE,
    job_id                TEXT REFERENCES jobs(id) ON DELETE SET NULL,
    trigger               TEXT NOT NULL CHECK (trigger IN ('manual', 'baseline', 'scheduled')),
    status                TEXT NOT NULL DEFAULT 'queued'
                          CHECK (status IN ('queued', 'running', 'completed', 'partial', 'failed')),
    country_code          TEXT NOT NULL DEFAULT 'US' CHECK (length(country_code) = 2 AND country_code GLOB '[A-Z][A-Z]'),
    location_code         INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code         TEXT NOT NULL DEFAULT 'en' CHECK (length(trim(language_code)) BETWEEN 2 AND 10),
    engines_snapshot      TEXT NOT NULL
                          CHECK (json_valid(engines_snapshot) AND json_type(engines_snapshot) = 'array' AND json_array_length(engines_snapshot) >= 1),
    expected_count        INTEGER NOT NULL DEFAULT 0 CHECK (expected_count >= 0),
    answered_count        INTEGER NOT NULL DEFAULT 0 CHECK (answered_count >= 0),
    no_answer_count       INTEGER NOT NULL DEFAULT 0 CHECK (no_answer_count >= 0),
    failed_count          INTEGER NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
    pending_count         INTEGER NOT NULL DEFAULT 0 CHECK (pending_count >= 0),
    engine_counts_json    TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(engine_counts_json) AND json_type(engine_counts_json) = 'object'),
    evaluator_mode        TEXT NOT NULL DEFAULT 'local' CHECK (evaluator_mode IN ('local', 'remote_api', 'stub')),
    evaluator_degraded    INTEGER NOT NULL DEFAULT 0 CHECK (evaluator_degraded IN (0, 1)),
    late_read_deadline_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now', '+23 hours')),
    created_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    completed_at          TEXT,
    CHECK (late_read_deadline_at >= created_at),
    CHECK (answered_count + no_answer_count + failed_count + pending_count = expected_count)
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_runs_one_active_per_tracker_uidx
    ON ai_runs (tracker_id)
    WHERE status IN ('queued', 'running');

CREATE INDEX IF NOT EXISTS ai_runs_project_created_idx
    ON ai_runs (project_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS ai_runs_project_status_created_idx
    ON ai_runs (project_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS ai_runs_job_idx
    ON ai_runs (job_id)
    WHERE job_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS ai_observations (
    id                  TEXT PRIMARY KEY NOT NULL
                        CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id          TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    run_id              TEXT NOT NULL REFERENCES ai_runs(id) ON DELETE CASCADE,
    prompt_id           TEXT NOT NULL REFERENCES ai_prompts(id) ON DELETE CASCADE,
    engine              TEXT NOT NULL
                        CHECK (engine IN (
                            'chatgpt', 'gemini', 'google_ai_overview',
                            'google_ai_mode', 'claude', 'perplexity'
                        )),
    branded             INTEGER NOT NULL CHECK (branded IN (0, 1)),
    collection_status   TEXT NOT NULL DEFAULT 'pending'
                        CHECK (collection_status IN ('pending', 'completed', 'failed')),
    outcome_status      TEXT
                        CHECK (outcome_status IS NULL OR outcome_status IN ('answered', 'no_answer', 'failed')),
    external_task_id    TEXT,
    model_name          TEXT,
    raw_answer_markdown TEXT,
    cleaned_answer_text TEXT,
    raw_metadata_json   TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(raw_metadata_json) AND json_type(raw_metadata_json) = 'object'),
    error_code          TEXT,
    error_message       TEXT,
    collected_at        TEXT,
    created_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (
        (collection_status = 'pending'   AND outcome_status IS NULL) OR
        (collection_status = 'completed' AND outcome_status IN ('answered', 'no_answer')) OR
        (collection_status = 'failed'    AND outcome_status = 'failed')
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_observations_run_prompt_engine_uidx
    ON ai_observations (run_id, prompt_id, engine);

CREATE INDEX IF NOT EXISTS ai_observations_project_prompt_idx
    ON ai_observations (project_id, prompt_id, created_at DESC);

CREATE INDEX IF NOT EXISTS ai_observations_run_status_idx
    ON ai_observations (run_id, collection_status, outcome_status);

CREATE TABLE IF NOT EXISTS ai_sources (
    id             TEXT PRIMARY KEY NOT NULL
                   CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    observation_id TEXT NOT NULL REFERENCES ai_observations(id) ON DELETE CASCADE,
    url            TEXT NOT NULL CHECK (length(url) BETWEEN 1 AND 16384),
    domain         TEXT NOT NULL CHECK (length(trim(domain)) BETWEEN 1 AND 255),
    title          TEXT CHECK (title IS NULL OR length(title) <= 10000),
    rank           INTEGER NOT NULL CHECK (rank >= 1),
    source_origin  TEXT NOT NULL DEFAULT 'reference'
                   CHECK (source_origin IN ('reference', 'inline_link', 'annotation')),
    created_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_sources_observation_url_uidx
    ON ai_sources (observation_id, url);

CREATE INDEX IF NOT EXISTS ai_sources_observation_rank_idx
    ON ai_sources (observation_id, rank ASC);

CREATE INDEX IF NOT EXISTS ai_sources_project_domain_idx
    ON ai_sources (project_id, domain);

CREATE TABLE IF NOT EXISTS ai_matches (
    id                   TEXT PRIMARY KEY NOT NULL
                         CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id           TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    observation_id       TEXT NOT NULL REFERENCES ai_observations(id) ON DELETE CASCADE,
    brand_name           TEXT NOT NULL CHECK (length(trim(brand_name)) BETWEEN 1 AND 120),
    brand_domain         TEXT NOT NULL CHECK (length(trim(brand_domain)) BETWEEN 1 AND 255),
    is_target_brand      INTEGER NOT NULL CHECK (is_target_brand IN (0, 1)),
    mentioned            INTEGER NOT NULL CHECK (mentioned IN (0, 1)),
    cited                INTEGER NOT NULL CHECK (cited IN (0, 1)),
    match_source         TEXT NOT NULL CHECK (match_source IN ('none', 'prose', 'citation', 'both')),
    first_mention_offset INTEGER CHECK (first_mention_offset IS NULL OR first_mention_offset >= 0),
    highlight_spans_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(highlight_spans_json) AND json_type(highlight_spans_json) = 'array'),
    sentiment            TEXT CHECK (sentiment IS NULL OR sentiment IN ('positive', 'neutral', 'negative', 'mixed')),
    score                REAL,
    created_at           TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (
        (match_source = 'none'     AND mentioned = 0 AND cited = 0) OR
        (match_source = 'prose'    AND mentioned = 1 AND cited = 0) OR
        (match_source = 'citation' AND mentioned = 0 AND cited = 1) OR
        (match_source = 'both'     AND mentioned = 1 AND cited = 1)
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_matches_observation_brand_domain_uidx
    ON ai_matches (observation_id, brand_domain);

CREATE INDEX IF NOT EXISTS ai_matches_observation_target_idx
    ON ai_matches (observation_id, is_target_brand);

CREATE INDEX IF NOT EXISTS ai_matches_project_target_idx
    ON ai_matches (project_id, is_target_brand, brand_domain);

-- +goose Down

DROP TABLE IF EXISTS ai_matches;
DROP TABLE IF EXISTS ai_sources;
DROP TABLE IF EXISTS ai_observations;
DROP TABLE IF EXISTS ai_runs;
DROP TRIGGER IF EXISTS ai_prompts_text_immutable_trg;
DROP TABLE IF EXISTS ai_prompts;
DROP TABLE IF EXISTS ai_trackers;
