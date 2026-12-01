-- +goose Up

CREATE TABLE spend_ledger (
    id                     TEXT PRIMARY KEY NOT NULL
                           CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id             TEXT NULL REFERENCES projects(id) ON DELETE SET NULL,
    provider               TEXT NOT NULL CHECK (provider IN ('dataforseo', 'openrouter')),
    endpoint               TEXT NOT NULL CHECK (length(trim(endpoint)) BETWEEN 1 AND 512),
    operation              TEXT NOT NULL CHECK (length(trim(operation)) BETWEEN 1 AND 128),
    channel                TEXT NOT NULL CHECK (channel IN ('paid', 'free')),
    estimated_usd          NUMERIC(12,6) NOT NULL DEFAULT 0 CHECK (estimated_usd >= 0),
    actual_usd             NUMERIC(12,6) NULL CHECK (actual_usd IS NULL OR actual_usd >= 0),
    charged_on_parse_error INTEGER NOT NULL DEFAULT 0 CHECK (charged_on_parse_error IN (0, 1)),
    http_status            INTEGER NULL CHECK (http_status IS NULL OR (http_status >= 0 AND http_status <= 599)),
    upstream_status_code   INTEGER NULL,
    request_id             TEXT NOT NULL CHECK (length(trim(request_id)) BETWEEN 1 AND 128),
    idempotency_key        TEXT NULL CHECK (idempotency_key IS NULL OR length(trim(idempotency_key)) BETWEEN 1 AND 256),
    created_at             TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (
        channel <> 'free' OR (
            estimated_usd = 0 AND
            (actual_usd IS NULL OR actual_usd = 0) AND
            charged_on_parse_error = 0
        )
    )
);

CREATE INDEX spend_ledger_created_at_idx
    ON spend_ledger (created_at DESC, id DESC);

CREATE INDEX spend_ledger_paid_created_at_idx
    ON spend_ledger (created_at DESC)
    WHERE channel = 'paid';

CREATE INDEX spend_ledger_project_created_at_idx
    ON spend_ledger (project_id, created_at DESC, id DESC)
    WHERE project_id IS NOT NULL;

CREATE UNIQUE INDEX spend_ledger_idempotency_key_idx
    ON spend_ledger (idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- +goose Down

DROP TABLE IF EXISTS spend_ledger;
