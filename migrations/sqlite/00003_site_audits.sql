-- +goose Up

-- 1. One row per site audit run
CREATE TABLE IF NOT EXISTS audits (
    id TEXT PRIMARY KEY NOT NULL
        CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    job_id TEXT REFERENCES jobs(id) ON DELETE SET NULL,
    start_url TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'running'
        CHECK (status IN ('running', 'completed', 'failed', 'cancelled')),
    config_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(config_json)),
    robots_txt TEXT,
    throttle_state_json TEXT CHECK (throttle_state_json IS NULL OR json_valid(throttle_state_json)),
    pages_crawled INTEGER NOT NULL DEFAULT 0,
    pages_total INTEGER NOT NULL DEFAULT 0,
    lighthouse_total INTEGER NOT NULL DEFAULT 0,
    lighthouse_completed INTEGER NOT NULL DEFAULT 0,
    lighthouse_failed INTEGER NOT NULL DEFAULT 0,
    current_phase TEXT NOT NULL DEFAULT 'start_probe'
        CHECK (current_phase IN (
            'start_probe', 'discovery', 'crawling',
            'lighthouse', 'finalizing', 'completed', 'failed', 'cancelled'
        )),
    error_code TEXT
        CHECK (error_code IS NULL OR error_code IN (
            'step_timeout', 'oom', 'cpu_limit', 'db_error',
            'step_output_too_large', 'workflow_internal', 'instance_lost',
            'cancelled', 'unknown'
        )),
    error_detail TEXT,
    failed_phase TEXT,
    started_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    completed_at TEXT
);

CREATE INDEX IF NOT EXISTS audits_project_started_idx
    ON audits (project_id, started_at DESC);
CREATE INDEX IF NOT EXISTS audits_job_id_idx
    ON audits (job_id) WHERE job_id IS NOT NULL;

-- 2. Transient crawl frontier (purged post-finalize or on cancel)
CREATE TABLE IF NOT EXISTS audit_frontier (
    audit_id TEXT NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    seq INTEGER PRIMARY KEY AUTOINCREMENT NOT NULL,
    url TEXT NOT NULL,
    depth INTEGER,
    source TEXT NOT NULL CHECK (source IN ('link', 'sitemap')),
    in_sitemap INTEGER NOT NULL DEFAULT 0 CHECK (in_sitemap IN (0, 1)),
    state TEXT NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'leased', 'crawled')),
    chunk_no INTEGER,
    UNIQUE (audit_id, url)
);

CREATE INDEX IF NOT EXISTS audit_frontier_claim_idx
    ON audit_frontier (audit_id, state, source, seq);
CREATE INDEX IF NOT EXISTS audit_frontier_sitemap_pending_idx
    ON audit_frontier (audit_id)
    WHERE state = 'pending' AND in_sitemap = 1;
CREATE INDEX IF NOT EXISTS audit_frontier_chunk_idx
    ON audit_frontier (audit_id, chunk_no, state)
    WHERE chunk_no IS NOT NULL;

-- 3. One row per crawled URL (3 key columns + 29 page metadata and HTTP columns)
CREATE TABLE IF NOT EXISTS audit_pages (
    id TEXT PRIMARY KEY NOT NULL,
    audit_id TEXT NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    url TEXT NOT NULL,
    -- HTTP & redirect
    status_code INTEGER,
    redirect_url TEXT,
    -- Head metadata
    title TEXT,
    meta_description TEXT,
    canonical_url TEXT,
    robots_meta TEXT,
    -- Open Graph
    og_title TEXT,
    og_description TEXT,
    og_image TEXT,
    -- Headings
    h1_count INTEGER NOT NULL DEFAULT 0,
    h2_count INTEGER NOT NULL DEFAULT 0,
    h3_count INTEGER NOT NULL DEFAULT 0,
    h4_count INTEGER NOT NULL DEFAULT 0,
    h5_count INTEGER NOT NULL DEFAULT 0,
    h6_count INTEGER NOT NULL DEFAULT 0,
    -- Content
    word_count INTEGER NOT NULL DEFAULT 0,
    -- Images
    images_total INTEGER NOT NULL DEFAULT 0,
    images_missing_alt INTEGER NOT NULL DEFAULT 0,
    -- Links
    internal_link_count INTEGER NOT NULL DEFAULT 0,
    external_link_count INTEGER NOT NULL DEFAULT 0,
    -- Structured data & indexability
    has_structured_data INTEGER NOT NULL DEFAULT 0 CHECK (has_structured_data IN (0, 1)),
    is_indexable INTEGER NOT NULL DEFAULT 1 CHECK (is_indexable IN (0, 1)),
    x_robots_tag TEXT,
    header_canonical_url TEXT,
    -- Crawl metadata & classification
    crawl_depth INTEGER,
    in_sitemap INTEGER NOT NULL DEFAULT 0 CHECK (in_sitemap IN (0, 1)),
    content_hash TEXT,
    fetch_class TEXT NOT NULL DEFAULT 'ok'
        CHECK (fetch_class IN ('ok', 'blocked', 'rate_limited', 'error')),
    -- Performance
    response_time_ms INTEGER,
    UNIQUE (audit_id, url)
);

CREATE INDEX IF NOT EXISTS audit_pages_audit_url_idx
    ON audit_pages (audit_id, url);
CREATE INDEX IF NOT EXISTS audit_pages_audit_fetch_class_idx
    ON audit_pages (audit_id, fetch_class);
CREATE INDEX IF NOT EXISTS audit_pages_audit_status_idx
    ON audit_pages (audit_id, status_code);

-- 4. Transient compressed per-page internal outlinks (max 500 targets/page; purged post-finalize)
CREATE TABLE IF NOT EXISTS audit_page_links (
    audit_id TEXT NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    page_id TEXT NOT NULL REFERENCES audit_pages(id) ON DELETE CASCADE,
    url TEXT NOT NULL,
    targets_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(targets_json)),
    PRIMARY KEY (audit_id, page_id)
);

-- 5. One row per (rule_id, affected page, optional dedupeKey)
CREATE TABLE IF NOT EXISTS audit_issues (
    id TEXT PRIMARY KEY NOT NULL,
    audit_id TEXT NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    page_id TEXT REFERENCES audit_pages(id) ON DELETE CASCADE,
    page_url TEXT NOT NULL,
    issue_type TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'info'
        CHECK (severity IN ('critical', 'warning', 'info')),
    details_json TEXT CHECK (details_json IS NULL OR json_valid(details_json))
);

CREATE INDEX IF NOT EXISTS audit_issues_audit_type_idx
    ON audit_issues (audit_id, issue_type);
CREATE INDEX IF NOT EXISTS audit_issues_audit_severity_idx
    ON audit_issues (audit_id, severity, issue_type, page_url);
CREATE INDEX IF NOT EXISTS audit_issues_page_id_idx
    ON audit_issues (page_id) WHERE page_id IS NOT NULL;

-- 6. Template-sampled Lighthouse results (mobile + desktop per sampled page, max 20 rows/audit)
CREATE TABLE IF NOT EXISTS audit_lighthouse_results (
    id TEXT PRIMARY KEY NOT NULL,
    audit_id TEXT NOT NULL REFERENCES audits(id) ON DELETE CASCADE,
    page_id TEXT NOT NULL REFERENCES audit_pages(id) ON DELETE CASCADE,
    strategy TEXT NOT NULL CHECK (strategy IN ('mobile', 'desktop')),
    performance_score INTEGER,
    accessibility_score INTEGER,
    best_practices_score INTEGER,
    seo_score INTEGER,
    lcp_ms REAL,
    cls REAL,
    inp_ms REAL,
    ttfb_ms REAL,
    error_message TEXT,
    cache_key TEXT,
    payload_size_bytes INTEGER,
    UNIQUE (audit_id, page_id, strategy)
);

CREATE INDEX IF NOT EXISTS audit_lighthouse_results_audit_id_idx
    ON audit_lighthouse_results (audit_id);
CREATE INDEX IF NOT EXISTS audit_lighthouse_results_page_id_idx
    ON audit_lighthouse_results (page_id);

-- 7. Per-project, per-host encrypted crawler credentials (never returned in plaintext)
CREATE TABLE IF NOT EXISTS crawler_credentials (
    id TEXT PRIMARY KEY NOT NULL
        CHECK (length(id) = 36 AND id GLOB '[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f]-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    host TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT 'cookie' CHECK (provider IN ('cookie')),
    secret_payload_enc TEXT NOT NULL,
    expires_at TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f000000Z', 'now')),
    UNIQUE (project_id, host)
);

CREATE INDEX IF NOT EXISTS crawler_credentials_project_idx
    ON crawler_credentials (project_id);

-- +goose Down
DROP TABLE IF EXISTS crawler_credentials;
DROP TABLE IF EXISTS audit_lighthouse_results;
DROP TABLE IF EXISTS audit_issues;
DROP TABLE IF EXISTS audit_page_links;
DROP TABLE IF EXISTS audit_pages;
DROP TABLE IF EXISTS audit_frontier;
DROP TABLE IF EXISTS audits;
