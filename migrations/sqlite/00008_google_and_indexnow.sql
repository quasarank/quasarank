-- +goose Up
ALTER TABLE projects
    ADD COLUMN indexnow_key TEXT NULL
    CHECK (indexnow_key IS NULL OR (length(indexnow_key) = 32 AND indexnow_key NOT GLOB '*[^0-9a-f]*'));

CREATE TABLE IF NOT EXISTS gsc_connections (
    id                      TEXT PRIMARY KEY NOT NULL
                            CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id              TEXT NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE
                            CHECK (length(project_id) = 36 AND project_id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    google_account_id       TEXT NOT NULL,
    account_email           TEXT,
    site_url                TEXT CHECK (site_url IS NULL OR length(trim(site_url)) > 0),
    permission_level        TEXT,
    access_token_enc        TEXT NOT NULL,
    refresh_token_enc       TEXT NOT NULL,
    token_expires_at        TEXT NOT NULL,
    granted_scopes          TEXT NOT NULL,
    auth_status             TEXT NOT NULL DEFAULT 'active'
                            CHECK (auth_status IN ('active', 'requires_reconnect', 'api_disabled')),
    last_error_code         TEXT,
    created_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now'))
);

CREATE INDEX IF NOT EXISTS gsc_connections_google_account_idx
    ON gsc_connections (google_account_id);

CREATE TABLE IF NOT EXISTS ga4_connections (
    id                      TEXT PRIMARY KEY NOT NULL
                            CHECK (length(id) = 36 AND id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    project_id              TEXT NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE
                            CHECK (length(project_id) = 36 AND project_id GLOB '[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]-[0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F][0-9a-fA-F]'),
    google_account_id       TEXT NOT NULL,
    account_email           TEXT,
    property_id             TEXT CHECK (property_id IS NULL OR (property_id GLOB 'properties/[0-9]*' AND length(property_id) > 11 AND substr(property_id, 12) NOT GLOB '*[^0-9]*')),
    property_display_name   TEXT,
    property_time_zone      TEXT,
    property_currency_code  TEXT,
    access_token_enc        TEXT NOT NULL,
    refresh_token_enc       TEXT NOT NULL,
    token_expires_at        TEXT NOT NULL,
    granted_scopes          TEXT NOT NULL,
    auth_status             TEXT NOT NULL DEFAULT 'active'
                            CHECK (auth_status IN ('active', 'requires_reconnect', 'api_disabled')),
    last_error_code         TEXT,
    created_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at              TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    CHECK (
        (property_id IS NULL AND property_display_name IS NULL AND property_time_zone IS NULL AND property_currency_code IS NULL)
        OR
        (property_id IS NOT NULL
            AND property_display_name IS NOT NULL AND length(trim(property_display_name)) > 0
            AND property_time_zone IS NOT NULL AND length(trim(property_time_zone)) > 0
            AND property_currency_code IS NOT NULL AND length(trim(property_currency_code)) > 0)
    )
);

CREATE INDEX IF NOT EXISTS ga4_connections_google_account_idx
    ON ga4_connections (google_account_id);

-- +goose Down
DROP TABLE IF EXISTS ga4_connections;
DROP TABLE IF EXISTS gsc_connections;
ALTER TABLE projects DROP COLUMN indexnow_key;
