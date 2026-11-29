-- +goose Up
CREATE TABLE IF NOT EXISTS lab_schema_meta (
    id INTEGER PRIMARY KEY NOT NULL CHECK (id = 1),
    schema_version INTEGER NOT NULL DEFAULT 1,
    initialized_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);
INSERT INTO lab_schema_meta (id, schema_version)
VALUES (1, 1)
ON CONFLICT (id) DO NOTHING;

-- +goose Down
DROP TABLE IF EXISTS lab_schema_meta;
