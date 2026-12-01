-- +goose Up

-- 1. One AI visibility tracker per project. Stores target brand override/aliases,
--    tracker-level competitor overrides, active engines, market, and schedule metadata.
CREATE TABLE IF NOT EXISTS public.ai_trackers (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id          UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    target_brand_name   TEXT CHECK (target_brand_name IS NULL OR char_length(btrim(target_brand_name)) BETWEEN 1 AND 120),
    target_brand_domain TEXT CHECK (target_brand_domain IS NULL OR char_length(btrim(target_brand_domain)) BETWEEN 1 AND 255),
    brand_aliases       JSONB NOT NULL DEFAULT '[]'::jsonb
                        CHECK (jsonb_typeof(brand_aliases) = 'array' AND jsonb_array_length(brand_aliases) <= 20),
    competitors_json    JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(competitors_json) = 'array'),
    enabled             BOOLEAN NOT NULL DEFAULT FALSE,
    active_engines      JSONB NOT NULL DEFAULT '["chatgpt", "gemini"]'::jsonb
                        CHECK (
                            jsonb_typeof(active_engines) = 'array' AND
                            jsonb_array_length(active_engines) BETWEEN 1 AND 6 AND
                            active_engines <@ '["chatgpt", "gemini", "google_ai_overview", "google_ai_mode", "claude", "perplexity"]'::jsonb
                        ),
    country_code        TEXT NOT NULL DEFAULT 'US' CHECK (country_code ~ '^[A-Z]{2}$'),
    location_code       INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code       TEXT NOT NULL DEFAULT 'en' CHECK (char_length(btrim(language_code)) BETWEEN 2 AND 10),
    schedule_interval   TEXT NOT NULL DEFAULT 'weekly' CHECK (schedule_interval IN ('daily', 'weekly', 'monthly')),
    schedule_id         UUID REFERENCES public.schedules(id) ON DELETE SET NULL,
    next_check_at       TIMESTAMPTZ,
    last_skip_reason    TEXT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_trackers_project_uidx
    ON public.ai_trackers (project_id);

CREATE INDEX IF NOT EXISTS ai_trackers_due_idx
    ON public.ai_trackers (enabled, next_check_at ASC)
    WHERE enabled = TRUE;

-- 2. Immutable tracked prompts. Text edits archive the prior row (archived_at = NOW())
--    and insert a replacement row referencing replaces_prompt_id.
CREATE TABLE IF NOT EXISTS public.ai_prompts (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id         UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    tracker_id         UUID NOT NULL REFERENCES public.ai_trackers(id) ON DELETE CASCADE,
    topic              TEXT NOT NULL DEFAULT 'General' CHECK (char_length(btrim(topic)) BETWEEN 1 AND 100),
    text               TEXT NOT NULL CHECK (char_length(btrim(text)) BETWEEN 1 AND 2000),
    paused             BOOLEAN NOT NULL DEFAULT FALSE,
    archived_at        TIMESTAMPTZ,
    replaces_prompt_id UUID REFERENCES public.ai_prompts(id) ON DELETE SET NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (replaces_prompt_id IS NULL OR replaces_prompt_id <> id)
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_prompts_tracker_active_text_uidx
    ON public.ai_prompts (tracker_id, text)
    WHERE archived_at IS NULL;

CREATE INDEX IF NOT EXISTS ai_prompts_tracker_archived_idx
    ON public.ai_prompts (tracker_id, archived_at NULLS FIRST, topic ASC);

CREATE INDEX IF NOT EXISTS ai_prompts_project_topic_idx
    ON public.ai_prompts (project_id, topic ASC);

CREATE INDEX IF NOT EXISTS ai_prompts_replaces_idx
    ON public.ai_prompts (replaces_prompt_id)
    WHERE replaces_prompt_id IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.enforce_ai_prompts_text_immutable()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.text IS DISTINCT FROM OLD.text THEN
        RAISE EXCEPTION 'ai_prompts.text is immutable; set archived_at and insert a new row with replaces_prompt_id';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER ai_prompts_text_immutable_trg
    BEFORE UPDATE ON public.ai_prompts
    FOR EACH ROW
    EXECUTE FUNCTION public.enforce_ai_prompts_text_immutable();

-- 3. AI visibility collection runs. Partial unique index enforces at most one active
--    (queued or running) run per tracker while allowing late-read backfills after publish.
CREATE TABLE IF NOT EXISTS public.ai_runs (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id            UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    tracker_id            UUID NOT NULL REFERENCES public.ai_trackers(id) ON DELETE CASCADE,
    job_id                UUID REFERENCES public.jobs(id) ON DELETE SET NULL,
    trigger               TEXT NOT NULL CHECK (trigger IN ('manual', 'baseline', 'scheduled')),
    status                TEXT NOT NULL DEFAULT 'queued'
                          CHECK (status IN ('queued', 'running', 'completed', 'partial', 'failed')),
    country_code          TEXT NOT NULL DEFAULT 'US' CHECK (country_code ~ '^[A-Z]{2}$'),
    location_code         INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code         TEXT NOT NULL DEFAULT 'en' CHECK (char_length(btrim(language_code)) BETWEEN 2 AND 10),
    engines_snapshot      JSONB NOT NULL
                          CHECK (jsonb_typeof(engines_snapshot) = 'array' AND jsonb_array_length(engines_snapshot) >= 1),
    expected_count        INTEGER NOT NULL DEFAULT 0 CHECK (expected_count >= 0),
    answered_count        INTEGER NOT NULL DEFAULT 0 CHECK (answered_count >= 0),
    no_answer_count       INTEGER NOT NULL DEFAULT 0 CHECK (no_answer_count >= 0),
    failed_count          INTEGER NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
    pending_count         INTEGER NOT NULL DEFAULT 0 CHECK (pending_count >= 0),
    engine_counts_json    JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(engine_counts_json) = 'object'),
    evaluator_mode        TEXT NOT NULL DEFAULT 'local' CHECK (evaluator_mode IN ('local', 'remote_api', 'stub')),
    evaluator_degraded    BOOLEAN NOT NULL DEFAULT FALSE,
    late_read_deadline_at TIMESTAMPTZ NOT NULL DEFAULT (NOW() + INTERVAL '23 hours'),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at          TIMESTAMPTZ,
    CHECK (late_read_deadline_at >= created_at),
    CHECK (answered_count + no_answer_count + failed_count + pending_count = expected_count)
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_runs_one_active_per_tracker_uidx
    ON public.ai_runs (tracker_id)
    WHERE status IN ('queued', 'running');

CREATE INDEX IF NOT EXISTS ai_runs_project_created_idx
    ON public.ai_runs (project_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS ai_runs_project_status_created_idx
    ON public.ai_runs (project_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS ai_runs_job_idx
    ON public.ai_runs (job_id)
    WHERE job_id IS NOT NULL;

-- 4. One observation per (run, prompt, engine). Pre-seeded as collection_status='pending'
--    when the run is created so expected_count is fixed up front.
CREATE TABLE IF NOT EXISTS public.ai_observations (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id          UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    run_id              UUID NOT NULL REFERENCES public.ai_runs(id) ON DELETE CASCADE,
    prompt_id           UUID NOT NULL REFERENCES public.ai_prompts(id) ON DELETE CASCADE,
    engine              TEXT NOT NULL
                        CHECK (engine IN (
                            'chatgpt', 'gemini', 'google_ai_overview',
                            'google_ai_mode', 'claude', 'perplexity'
                        )),
    branded             BOOLEAN NOT NULL,
    collection_status   TEXT NOT NULL DEFAULT 'pending'
                        CHECK (collection_status IN ('pending', 'completed', 'failed')),
    outcome_status      TEXT
                        CHECK (outcome_status IS NULL OR outcome_status IN ('answered', 'no_answer', 'failed')),
    external_task_id    TEXT,
    model_name          TEXT,
    raw_answer_markdown TEXT,
    cleaned_answer_text TEXT,
    raw_metadata_json   JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(raw_metadata_json) = 'object'),
    error_code          TEXT,
    error_message       TEXT,
    collected_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (
        (collection_status = 'pending'   AND outcome_status IS NULL) OR
        (collection_status = 'completed' AND outcome_status IN ('answered', 'no_answer')) OR
        (collection_status = 'failed'    AND outcome_status = 'failed')
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_observations_run_prompt_engine_uidx
    ON public.ai_observations (run_id, prompt_id, engine);

CREATE INDEX IF NOT EXISTS ai_observations_project_prompt_idx
    ON public.ai_observations (project_id, prompt_id, created_at DESC);

CREATE INDEX IF NOT EXISTS ai_observations_run_status_idx
    ON public.ai_observations (run_id, collection_status, outcome_status);

-- 5. Normalized, deduplicated citation URLs in engine-reported 1-based rank order.
CREATE TABLE IF NOT EXISTS public.ai_sources (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id     UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    observation_id UUID NOT NULL REFERENCES public.ai_observations(id) ON DELETE CASCADE,
    url            TEXT NOT NULL CHECK (char_length(url) BETWEEN 1 AND 16384),
    domain         TEXT NOT NULL CHECK (char_length(btrim(domain)) BETWEEN 1 AND 255),
    title          TEXT CHECK (title IS NULL OR char_length(title) <= 10000),
    rank           INTEGER NOT NULL CHECK (rank >= 1),
    source_origin  TEXT NOT NULL DEFAULT 'reference'
                   CHECK (source_origin IN ('reference', 'inline_link', 'annotation')),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_sources_observation_url_uidx
    ON public.ai_sources (observation_id, url);

CREATE INDEX IF NOT EXISTS ai_sources_observation_rank_idx
    ON public.ai_sources (observation_id, rank ASC);

CREATE INDEX IF NOT EXISTS ai_sources_project_domain_idx
    ON public.ai_sources (project_id, domain);

-- 6. Point-in-time brand evaluation results. brand_name and brand_domain are copied
--    at match time so subsequent brand renames or domain changes never corrupt history.
CREATE TABLE IF NOT EXISTS public.ai_matches (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id           UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    observation_id       UUID NOT NULL REFERENCES public.ai_observations(id) ON DELETE CASCADE,
    brand_name           TEXT NOT NULL CHECK (char_length(btrim(brand_name)) BETWEEN 1 AND 120),
    brand_domain         TEXT NOT NULL CHECK (char_length(btrim(brand_domain)) BETWEEN 1 AND 255),
    is_target_brand      BOOLEAN NOT NULL,
    mentioned            BOOLEAN NOT NULL,
    cited                BOOLEAN NOT NULL,
    match_source         TEXT NOT NULL CHECK (match_source IN ('none', 'prose', 'citation', 'both')),
    first_mention_offset INTEGER CHECK (first_mention_offset IS NULL OR first_mention_offset >= 0),
    highlight_spans_json JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(highlight_spans_json) = 'array'),
    sentiment            TEXT CHECK (sentiment IS NULL OR sentiment IN ('positive', 'neutral', 'negative', 'mixed')),
    score                DOUBLE PRECISION,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (
        (match_source = 'none'     AND mentioned = FALSE AND cited = FALSE) OR
        (match_source = 'prose'    AND mentioned = TRUE  AND cited = FALSE) OR
        (match_source = 'citation' AND mentioned = FALSE AND cited = TRUE)  OR
        (match_source = 'both'     AND mentioned = TRUE  AND cited = TRUE)
    )
);

CREATE UNIQUE INDEX IF NOT EXISTS ai_matches_observation_brand_domain_uidx
    ON public.ai_matches (observation_id, brand_domain);

CREATE INDEX IF NOT EXISTS ai_matches_observation_target_idx
    ON public.ai_matches (observation_id, is_target_brand);

CREATE INDEX IF NOT EXISTS ai_matches_project_target_idx
    ON public.ai_matches (project_id, is_target_brand, brand_domain);

-- +goose Down

DROP TABLE IF EXISTS public.ai_matches;
DROP TABLE IF EXISTS public.ai_sources;
DROP TABLE IF EXISTS public.ai_observations;
DROP TABLE IF EXISTS public.ai_runs;
DROP TRIGGER IF EXISTS ai_prompts_text_immutable_trg ON public.ai_prompts;
DROP FUNCTION IF EXISTS public.enforce_ai_prompts_text_immutable();
DROP TABLE IF EXISTS public.ai_prompts;
DROP TABLE IF EXISTS public.ai_trackers;
