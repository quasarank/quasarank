-- +goose Up

-- 1. Canonical saved keyword list per project and national market.
CREATE TABLE IF NOT EXISTS public.saved_keywords (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id    UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    keyword       TEXT NOT NULL
                  CHECK (char_length(btrim(keyword)) BETWEEN 1 AND 255)
                  CHECK (keyword = lower(btrim(keyword))),
    location_code INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code TEXT NOT NULL DEFAULT 'en'
                  CHECK (char_length(btrim(language_code)) BETWEEN 2 AND 10),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT saved_keywords_unique_project_keyword_location_language
        UNIQUE (project_id, keyword, location_code, language_code)
);

CREATE INDEX IF NOT EXISTS saved_keywords_project_created_idx
    ON public.saved_keywords (project_id, created_at DESC, id ASC);

-- 2. Project-scoped color tags for organizing saved keywords.
CREATE TABLE IF NOT EXISTS public.saved_keyword_tags (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id      UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    name            TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 64),
    normalized_name TEXT NOT NULL
                    CHECK (char_length(btrim(normalized_name)) BETWEEN 1 AND 64)
                    CHECK (normalized_name = lower(btrim(normalized_name))),
    color           TEXT
                    CHECK (
                        color IS NULL OR color IN (
                            'slate', 'rose', 'amber', 'lime',
                            'emerald', 'sky', 'violet', 'fuchsia'
                        )
                    ),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT saved_keyword_tags_project_normalized_name_idx
        UNIQUE (project_id, normalized_name)
);

CREATE INDEX IF NOT EXISTS saved_keyword_tags_project_name_idx
    ON public.saved_keyword_tags (project_id, name);

-- 3. Many-to-many join between saved_keywords and saved_keyword_tags.
CREATE TABLE IF NOT EXISTS public.saved_keyword_tag_assignments (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    saved_keyword_id UUID NOT NULL REFERENCES public.saved_keywords(id) ON DELETE CASCADE,
    tag_id           UUID NOT NULL REFERENCES public.saved_keyword_tags(id) ON DELETE CASCADE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT saved_keyword_tag_assignments_unique_idx
        UNIQUE (saved_keyword_id, tag_id)
);

CREATE INDEX IF NOT EXISTS saved_keyword_tag_assignments_tag_idx
    ON public.saved_keyword_tag_assignments (tag_id);

-- 4. Latest cached NATIONAL keyword metrics per project and market.
--    INVARIANT: City/county local overrides NEVER write to this table.
CREATE TABLE IF NOT EXISTS public.keyword_metrics (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id         UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    keyword            TEXT NOT NULL
                       CHECK (char_length(btrim(keyword)) BETWEEN 1 AND 255)
                       CHECK (keyword = lower(btrim(keyword))),
    location_code      INTEGER NOT NULL CHECK (location_code > 0),
    language_code      TEXT NOT NULL DEFAULT 'en'
                       CHECK (char_length(btrim(language_code)) BETWEEN 2 AND 10),
    search_volume      INTEGER CHECK (search_volume IS NULL OR search_volume >= 0),
    cpc                DOUBLE PRECISION CHECK (cpc IS NULL OR cpc >= 0),
    competition        DOUBLE PRECISION
                       CHECK (competition IS NULL OR (competition >= 0 AND competition <= 1)),
    keyword_difficulty INTEGER
                       CHECK (keyword_difficulty IS NULL OR (keyword_difficulty >= 0 AND keyword_difficulty <= 100)),
    intent             TEXT
                       CHECK (
                           intent IS NULL OR intent IN (
                               'informational', 'commercial', 'transactional',
                               'navigational', 'unknown'
                           )
                       ),
    monthly_searches   JSONB NOT NULL DEFAULT '[]'::jsonb
                       CHECK (jsonb_typeof(monthly_searches) = 'array'),
    fetched_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT keyword_metrics_unique_project_keyword_location_language
        UNIQUE (project_id, keyword, location_code, language_code)
);

CREATE INDEX IF NOT EXISTS keyword_metrics_lookup_idx
    ON public.keyword_metrics (project_id, keyword, location_code, language_code, fetched_at DESC);

-- +goose Down

DROP TABLE IF EXISTS public.keyword_metrics;
DROP TABLE IF EXISTS public.saved_keyword_tag_assignments;
DROP TABLE IF EXISTS public.saved_keyword_tags;
DROP TABLE IF EXISTS public.saved_keywords;
