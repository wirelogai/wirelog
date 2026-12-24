-- Relational schema. Times are Unix milliseconds in UTC, IDs are UUIDs made by
-- the server, and secret keys are kept only as SHA-256 hashes.

CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

-- Sessions the administrator signed out of before they expired.
CREATE TABLE ended_sessions (
    id TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL
) STRICT;

CREATE TABLE projects (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    public_key TEXT NOT NULL UNIQUE,
    secret_key_hash TEXT NOT NULL UNIQUE,
    secret_key_prefix TEXT NOT NULL,
    created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE project_api_keys (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('public', 'secret')),
    name TEXT NOT NULL,
    key_hash TEXT NOT NULL UNIQUE,
    key_hint TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_used_at INTEGER
) STRICT;

CREATE INDEX idx_project_api_keys_project ON project_api_keys(project_id);

CREATE TABLE access_tokens (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    token_prefix TEXT NOT NULL,
    scopes TEXT NOT NULL, -- JSON array
    created_at INTEGER NOT NULL,
    expires_at INTEGER,
    last_used_at INTEGER
) STRICT;

CREATE INDEX idx_access_tokens_project ON access_tokens(project_id);

-- The row without a project is the instance-wide policy; project rows overlay it.
CREATE TABLE policies (
    project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
    policy TEXT NOT NULL, -- JSON object
    updated_at INTEGER NOT NULL
) STRICT;

CREATE UNIQUE INDEX idx_policies_scope ON policies(COALESCE(project_id, ''));

-- Rows outlive their project so erasures can be re-applied to a restored backup.
CREATE TABLE gdpr_audit_log (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('erasure', 'export')),
    user_id TEXT NOT NULL,
    requested_at INTEGER NOT NULL,
    completed_at INTEGER,
    -- 1 while an erasure still has to be written to the backup bucket
    bucket_pending INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX idx_gdpr_audit_log_completed ON gdpr_audit_log(action, completed_at);
CREATE INDEX idx_gdpr_audit_log_bucket_pending ON gdpr_audit_log(id) WHERE bucket_pending = 1;

CREATE TABLE usage_daily (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    date TEXT NOT NULL, -- YYYY-MM-DD, UTC
    events_ingested INTEGER NOT NULL DEFAULT 0,
    queries_run INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, date)
) STRICT;

CREATE TABLE dashboards (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    dashboard_key TEXT NOT NULL,
    title TEXT NOT NULL,
    current_version INTEGER NOT NULL,
    ordering INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (project_id, dashboard_key)
) STRICT;

CREATE TABLE dashboard_versions (
    dashboard_id TEXT NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    source_yaml TEXT NOT NULL,
    config_json TEXT NOT NULL,
    checksum TEXT NOT NULL,
    synced_at INTEGER NOT NULL,
    PRIMARY KEY (dashboard_id, version)
) STRICT;
