-- +goose Up

-- 1. Rank tracking configurations (one per project + domain + market [+ optional sub-national location_name]).
CREATE TABLE public.rank_tracking_configs (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id             UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    domain                 TEXT NOT NULL CHECK (char_length(btrim(domain)) BETWEEN 1 AND 255),
    country_code           TEXT NOT NULL DEFAULT 'US' CHECK (country_code ~ '^[A-Z]{2}$'),
    location_code          INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code          TEXT NOT NULL DEFAULT 'en' CHECK (char_length(btrim(language_code)) BETWEEN 2 AND 10),
    location_name          TEXT NULL CHECK (location_name IS NULL OR char_length(btrim(location_name)) BETWEEN 1 AND 200),
    devices                TEXT NOT NULL DEFAULT 'both' CHECK (devices IN ('both', 'desktop', 'mobile')),
    serp_depth             INTEGER NOT NULL DEFAULT 20 CHECK (serp_depth BETWEEN 10 AND 100 AND serp_depth % 10 = 0),
    schedule_interval      TEXT NOT NULL DEFAULT 'manual' CHECK (schedule_interval IN ('manual', 'daily', 'weekly', 'monthly')),
    schedule_id            UUID NULL REFERENCES public.schedules(id) ON DELETE SET NULL,
    schedule_timezone      TEXT NOT NULL DEFAULT 'UTC' CHECK (char_length(btrim(schedule_timezone)) BETWEEN 1 AND 64),
    is_active              BOOLEAN NOT NULL DEFAULT TRUE,
    -- Updated ONLY when a run finishes with at least one checked keyword ('completed' or 'partial').
    -- A newer failed run NEVER clears or overwrites this timestamp.
    last_successful_run_at TIMESTAMPTZ NULL,
    next_check_at          TIMESTAMPTZ NULL,
    last_skip_reason       TEXT NULL CHECK (
        last_skip_reason IS NULL OR last_skip_reason IN ('no_keywords', 'budget_exceeded', 'active_job_in_flight')
    ),
    created_at             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX rank_tracking_configs_project_active_created_idx
    ON public.rank_tracking_configs (project_id, is_active, created_at ASC);

CREATE UNIQUE INDEX rank_tracking_configs_national_idx
    ON public.rank_tracking_configs (project_id, domain, location_code, language_code)
    WHERE location_name IS NULL;

CREATE UNIQUE INDEX rank_tracking_configs_subnational_idx
    ON public.rank_tracking_configs (project_id, domain, location_code, language_code, location_name)
    WHERE location_name IS NOT NULL;

CREATE INDEX rank_tracking_configs_schedule_idx
    ON public.rank_tracking_configs (schedule_id)
    WHERE schedule_id IS NOT NULL;

-- 2. Tracked keywords per rank tracking configuration.
CREATE TABLE public.rank_tracking_keywords (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    config_id          UUID NOT NULL REFERENCES public.rank_tracking_configs(id) ON DELETE CASCADE,
    project_id         UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    keyword            TEXT NOT NULL CHECK (char_length(btrim(keyword)) BETWEEN 1 AND 200),
    match_case         BOOLEAN NOT NULL DEFAULT FALSE,
    search_volume      INTEGER NULL CHECK (search_volume IS NULL OR search_volume >= 0),
    keyword_difficulty INTEGER NULL CHECK (keyword_difficulty IS NULL OR keyword_difficulty BETWEEN 0 AND 100),
    cpc                DOUBLE PRECISION NULL CHECK (cpc IS NULL OR cpc >= 0),
    metrics_fetched_at TIMESTAMPTZ NULL,
    pinned_at          TIMESTAMPTZ NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX rank_tracking_keywords_config_keyword_idx
    ON public.rank_tracking_keywords (config_id, keyword);

CREATE INDEX rank_tracking_keywords_config_pinned_created_idx
    ON public.rank_tracking_keywords (config_id, pinned_at DESC NULLS LAST, created_at ASC);

CREATE INDEX rank_tracking_keywords_project_idx
    ON public.rank_tracking_keywords (project_id);

-- 3. Individual rank check execution runs (manual or scheduled).
CREATE TABLE public.rank_check_runs (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    config_id          UUID NOT NULL REFERENCES public.rank_tracking_configs(id) ON DELETE CASCADE,
    project_id         UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    job_id             UUID NULL REFERENCES public.jobs(id) ON DELETE SET NULL,
    trigger            TEXT NOT NULL DEFAULT 'manual' CHECK (trigger IN ('manual', 'scheduled')),
    status             TEXT NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending', 'running', 'completed', 'partial', 'failed', 'cancelled')),
    keywords_total     INTEGER NOT NULL DEFAULT 0 CHECK (keywords_total >= 0),
    keywords_checked   INTEGER NOT NULL DEFAULT 0 CHECK (keywords_checked >= 0),
    is_subset_run      BOOLEAN NOT NULL DEFAULT FALSE,
    estimated_cost_usd NUMERIC(12, 6) NOT NULL DEFAULT 0 CHECK (estimated_cost_usd >= 0),
    actual_cost_usd    NUMERIC(12, 6) NOT NULL DEFAULT 0 CHECK (actual_cost_usd >= 0),
    error_message      TEXT NULL,
    started_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at       TIMESTAMPTZ NULL,
    CHECK (
        (status IN ('completed', 'partial', 'failed', 'cancelled') AND completed_at IS NOT NULL) OR
        (status IN ('pending', 'running') AND completed_at IS NULL)
    )
);

CREATE INDEX rank_check_runs_config_started_idx
    ON public.rank_check_runs (config_id, started_at DESC, id DESC);

CREATE INDEX rank_check_runs_project_started_idx
    ON public.rank_check_runs (project_id, started_at DESC);

CREATE UNIQUE INDEX rank_check_runs_one_active_per_config_idx
    ON public.rank_check_runs (config_id)
    WHERE status IN ('pending', 'running');

-- 4. Historical rank snapshots (one row per run + keyword + device).
--    HARD INVARIANT: keyword_id intentionally has NO foreign key to rank_tracking_keywords(id)
--    so removing a tracked keyword never deletes or cascades its historical rank curve.
CREATE TABLE public.rank_snapshots (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id        UUID NOT NULL REFERENCES public.rank_check_runs(id) ON DELETE CASCADE,
    config_id     UUID NOT NULL REFERENCES public.rank_tracking_configs(id) ON DELETE CASCADE,
    project_id    UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    keyword_id    UUID NOT NULL,
    keyword       TEXT NOT NULL CHECK (char_length(btrim(keyword)) BETWEEN 1 AND 200),
    device        TEXT NOT NULL CHECK (device IN ('desktop', 'mobile')),
    position      INTEGER NULL CHECK (position IS NULL OR position >= 1),
    url           TEXT NULL,
    serp_features JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(serp_features) = 'array'),
    checked_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX rank_snapshots_run_keyword_device_idx
    ON public.rank_snapshots (run_id, keyword_id, device);

CREATE INDEX rank_snapshots_config_keyword_device_checked_idx
    ON public.rank_snapshots (config_id, keyword_id, device, checked_at DESC);

CREATE INDEX rank_snapshots_project_checked_idx
    ON public.rank_snapshots (project_id, checked_at DESC);

-- +goose Down

DROP TABLE IF EXISTS public.rank_snapshots;
DROP TABLE IF EXISTS public.rank_check_runs;
DROP TABLE IF EXISTS public.rank_tracking_keywords;
DROP TABLE IF EXISTS public.rank_tracking_configs;
