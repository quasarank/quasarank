-- +goose Up
CREATE TABLE IF NOT EXISTS public.lab_schema_meta (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    schema_version INTEGER NOT NULL DEFAULT 1,
    initialized_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
INSERT INTO public.lab_schema_meta (id, schema_version)
VALUES (1, 1)
ON CONFLICT (id) DO NOTHING;

-- +goose Down
DROP TABLE IF EXISTS public.lab_schema_meta;
