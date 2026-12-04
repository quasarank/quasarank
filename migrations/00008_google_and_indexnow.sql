-- +goose Up
ALTER TABLE public.projects
    ADD COLUMN IF NOT EXISTS indexnow_key TEXT;

ALTER TABLE public.projects
    DROP CONSTRAINT IF EXISTS projects_indexnow_key_hex_check;

ALTER TABLE public.projects
    ADD CONSTRAINT projects_indexnow_key_hex_check
    CHECK (indexnow_key IS NULL OR indexnow_key ~ '^[0-9a-f]{32}$');

CREATE TABLE IF NOT EXISTS public.gsc_connections (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id              UUID NOT NULL UNIQUE REFERENCES public.projects(id) ON DELETE CASCADE,
    google_account_id       TEXT NOT NULL,
    account_email           TEXT,
    -- Stored verbatim from Google sites.list ("sc-domain:example.com" or "https://example.com/").
    -- NULL after OAuth consent until the user binds a verified site. Never normalized.
    site_url                TEXT CHECK (site_url IS NULL OR btrim(site_url) <> ''),
    permission_level        TEXT,
    access_token_enc        TEXT NOT NULL,
    refresh_token_enc       TEXT NOT NULL,
    token_expires_at        TIMESTAMPTZ NOT NULL,
    granted_scopes          TEXT NOT NULL,
    auth_status             TEXT NOT NULL DEFAULT 'active'
                            CHECK (auth_status IN ('active', 'requires_reconnect', 'api_disabled')),
    last_error_code         TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS gsc_connections_google_account_idx
    ON public.gsc_connections (google_account_id);

CREATE TABLE IF NOT EXISTS public.ga4_connections (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id              UUID NOT NULL UNIQUE REFERENCES public.projects(id) ON DELETE CASCADE,
    google_account_id       TEXT NOT NULL,
    account_email           TEXT,
    -- Canonical GA4 resource name ("properties/{digits}"). All four property metadata columns
    -- are NULL after OAuth consent and populated atomically when a property is bound in 30/20.
    property_id             TEXT CHECK (property_id IS NULL OR property_id ~ '^properties/[0-9]+$'),
    property_display_name   TEXT,
    property_time_zone      TEXT,
    property_currency_code  TEXT,
    access_token_enc        TEXT NOT NULL,
    refresh_token_enc       TEXT NOT NULL,
    token_expires_at        TIMESTAMPTZ NOT NULL,
    granted_scopes          TEXT NOT NULL,
    auth_status             TEXT NOT NULL DEFAULT 'active'
                            CHECK (auth_status IN ('active', 'requires_reconnect', 'api_disabled')),
    last_error_code         TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ga4_connections_property_fields_consistent CHECK (
        (property_id IS NULL AND property_display_name IS NULL AND property_time_zone IS NULL AND property_currency_code IS NULL)
        OR
        (property_id IS NOT NULL
            AND property_display_name IS NOT NULL AND btrim(property_display_name) <> ''
            AND property_time_zone IS NOT NULL AND btrim(property_time_zone) <> ''
            AND property_currency_code IS NOT NULL AND btrim(property_currency_code) <> '')
    )
);

CREATE INDEX IF NOT EXISTS ga4_connections_google_account_idx
    ON public.ga4_connections (google_account_id);

-- +goose Down
DROP TABLE IF EXISTS public.ga4_connections;
DROP TABLE IF EXISTS public.gsc_connections;

ALTER TABLE public.projects
    DROP CONSTRAINT IF EXISTS projects_indexnow_key_hex_check;

ALTER TABLE public.projects
    DROP COLUMN IF EXISTS indexnow_key;
