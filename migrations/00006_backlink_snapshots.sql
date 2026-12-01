-- +goose Up

-- Retained backlink profile snapshots. Each row keeps its original domain
-- even if public.projects.domain is subsequently edited.
CREATE TABLE IF NOT EXISTS public.backlink_snapshots (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id             UUID NOT NULL REFERENCES public.projects(id) ON DELETE CASCADE,
    domain                 TEXT NOT NULL CHECK (char_length(btrim(domain)) BETWEEN 1 AND 255),
    rank                   INTEGER CHECK (rank IS NULL OR (rank >= 0 AND rank <= 100)),
    backlinks              BIGINT CHECK (backlinks IS NULL OR backlinks >= 0),
    referring_domains      BIGINT CHECK (referring_domains IS NULL OR referring_domains >= 0),
    broken_backlinks       BIGINT CHECK (broken_backlinks IS NULL OR broken_backlinks >= 0),
    new_backlinks          BIGINT CHECK (new_backlinks IS NULL OR new_backlinks >= 0),
    lost_backlinks         BIGINT CHECK (lost_backlinks IS NULL OR lost_backlinks >= 0),
    new_referring_domains  BIGINT CHECK (new_referring_domains IS NULL OR new_referring_domains >= 0),
    lost_referring_domains BIGINT CHECK (lost_referring_domains IS NULL OR lost_referring_domains >= 0),
    captured_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS backlink_snapshots_project_captured_idx
    ON public.backlink_snapshots (project_id, captured_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS backlink_snapshots_project_domain_captured_idx
    ON public.backlink_snapshots (project_id, domain, captured_at DESC);

-- +goose Down

DROP TABLE IF EXISTS public.backlink_snapshots;
