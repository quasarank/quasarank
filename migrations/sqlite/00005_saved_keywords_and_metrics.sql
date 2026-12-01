-- +goose Up

CREATE TABLE IF NOT EXISTS saved_keywords (
    id            TEXT PRIMARY KEY NOT NULL
                  CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    keyword       TEXT NOT NULL
                  CHECK (length(trim(keyword)) BETWEEN 1 AND 255)
                  CHECK (keyword = lower(trim(keyword))),
    location_code INTEGER NOT NULL DEFAULT 2840 CHECK (location_code > 0),
    language_code TEXT NOT NULL DEFAULT 'en'
                  CHECK (length(trim(language_code)) BETWEEN 2 AND 10),
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CONSTRAINT saved_keywords_unique_project_keyword_location_language
        UNIQUE (project_id, keyword, location_code, language_code)
);

CREATE INDEX IF NOT EXISTS saved_keywords_project_created_idx
    ON saved_keywords (project_id, created_at DESC, id ASC);

CREATE TABLE IF NOT EXISTS saved_keyword_tags (
    id              TEXT PRIMARY KEY NOT NULL
                    CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id      TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name            TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 64),
    normalized_name TEXT NOT NULL
                    CHECK (length(trim(normalized_name)) BETWEEN 1 AND 64)
                    CHECK (normalized_name = lower(trim(normalized_name))),
    color           TEXT
                    CHECK (
                        color IS NULL OR color IN (
                            'slate', 'rose', 'amber', 'lime',
                            'emerald', 'sky', 'violet', 'fuchsia'
                        )
                    ),
    created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CONSTRAINT saved_keyword_tags_project_normalized_name_idx
        UNIQUE (project_id, normalized_name)
);

CREATE INDEX IF NOT EXISTS saved_keyword_tags_project_name_idx
    ON saved_keyword_tags (project_id, name);

CREATE TABLE IF NOT EXISTS saved_keyword_tag_assignments (
    id               TEXT PRIMARY KEY NOT NULL
                     CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    saved_keyword_id TEXT NOT NULL REFERENCES saved_keywords(id) ON DELETE CASCADE,
    tag_id           TEXT NOT NULL REFERENCES saved_keyword_tags(id) ON DELETE CASCADE,
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CONSTRAINT saved_keyword_tag_assignments_unique_idx
        UNIQUE (saved_keyword_id, tag_id)
);

CREATE INDEX IF NOT EXISTS saved_keyword_tag_assignments_tag_idx
    ON saved_keyword_tag_assignments (tag_id);

CREATE TABLE IF NOT EXISTS keyword_metrics (
    id                 TEXT PRIMARY KEY NOT NULL
                       CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id         TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    keyword            TEXT NOT NULL
                       CHECK (length(trim(keyword)) BETWEEN 1 AND 255)
                       CHECK (keyword = lower(trim(keyword))),
    location_code      INTEGER NOT NULL CHECK (location_code > 0),
    language_code      TEXT NOT NULL DEFAULT 'en'
                       CHECK (length(trim(language_code)) BETWEEN 2 AND 10),
    search_volume      INTEGER CHECK (search_volume IS NULL OR search_volume >= 0),
    cpc                REAL CHECK (cpc IS NULL OR cpc >= 0),
    competition        REAL CHECK (competition IS NULL OR (competition >= 0 AND competition <= 1)),
    keyword_difficulty INTEGER CHECK (keyword_difficulty IS NULL OR (keyword_difficulty >= 0 AND keyword_difficulty <= 100)),
    intent             TEXT
                       CHECK (
                           intent IS NULL OR intent IN (
                               'informational', 'commercial', 'transactional',
                               'navigational', 'unknown'
                           )
                       ),
    monthly_searches   TEXT NOT NULL DEFAULT '[]'
                       CHECK (json_valid(monthly_searches) AND json_type(monthly_searches) = 'array'),
    fetched_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CONSTRAINT keyword_metrics_unique_project_keyword_location_language
        UNIQUE (project_id, keyword, location_code, language_code)
);

CREATE INDEX IF NOT EXISTS keyword_metrics_lookup_idx
    ON keyword_metrics (project_id, keyword, location_code, language_code, fetched_at DESC);

-- +goose Down

DROP TABLE IF EXISTS keyword_metrics;
DROP TABLE IF EXISTS saved_keyword_tag_assignments;
DROP TABLE IF EXISTS saved_keyword_tags;
DROP TABLE IF EXISTS saved_keywords;
