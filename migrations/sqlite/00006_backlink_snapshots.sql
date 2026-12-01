-- +goose Up

CREATE TABLE IF NOT EXISTS backlink_snapshots (
    id                     TEXT PRIMARY KEY NOT NULL
                           CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id             TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    domain                 TEXT NOT NULL CHECK (length(trim(domain)) BETWEEN 1 AND 255),
    rank                   INTEGER CHECK (rank IS NULL OR (rank >= 0 AND rank <= 100)),
    backlinks              INTEGER CHECK (backlinks IS NULL OR backlinks >= 0),
    referring_domains      INTEGER CHECK (referring_domains IS NULL OR referring_domains >= 0),
    broken_backlinks       INTEGER CHECK (broken_backlinks IS NULL OR broken_backlinks >= 0),
    new_backlinks          INTEGER CHECK (new_backlinks IS NULL OR new_backlinks >= 0),
    lost_backlinks         INTEGER CHECK (lost_backlinks IS NULL OR lost_backlinks >= 0),
    new_referring_domains  INTEGER CHECK (new_referring_domains IS NULL OR new_referring_domains >= 0),
    lost_referring_domains INTEGER CHECK (lost_referring_domains IS NULL OR lost_referring_domains >= 0),
    captured_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE INDEX IF NOT EXISTS backlink_snapshots_project_captured_idx
    ON backlink_snapshots (project_id, captured_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS backlink_snapshots_project_domain_captured_idx
    ON backlink_snapshots (project_id, domain, captured_at DESC);

-- +goose Down

DROP TABLE IF EXISTS backlink_snapshots;
