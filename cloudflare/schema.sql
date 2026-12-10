-- SupportFlast Cloudflare D1 SQLite Schema
-- Tất cả bảng & chỉ mục cho Worker Edge Backend + Package Storage

CREATE TABLE IF NOT EXISTS system_kv (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TEXT
);

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    username TEXT UNIQUE NOT NULL,
    email TEXT UNIQUE NOT NULL,
    password_hash TEXT NOT NULL,
    security_pin_hash TEXT DEFAULT '',
    display_name TEXT,
    role TEXT NOT NULL DEFAULT 'user',
    avatar TEXT,
    is_active INTEGER DEFAULT 1,
    created_at TEXT,
    updated_at TEXT,
    last_login TEXT
);

CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_role ON users(role);

CREATE TABLE IF NOT EXISTS apps (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    version TEXT NOT NULL,
    platform TEXT,
    category TEXT,
    "desc" TEXT,
    icon TEXT DEFAULT '🚀',
    file_name TEXT,
    size_bytes INTEGER DEFAULT 0,
    size_formatted TEXT,
    sha256 TEXT,
    author TEXT,
    downloads INTEGER DEFAULT 0,
    status TEXT DEFAULT 'published',
    published_at TEXT,
    download_url TEXT,
    video_url TEXT,
    guide TEXT,
    storage_mode TEXT DEFAULT 'none',
    user_id TEXT
);

CREATE INDEX IF NOT EXISTS idx_apps_status ON apps(status);
CREATE INDEX IF NOT EXISTS idx_apps_category ON apps(category);
CREATE INDEX IF NOT EXISTS idx_apps_platform ON apps(platform);
CREATE INDEX IF NOT EXISTS idx_apps_published_at ON apps(published_at);

CREATE TABLE IF NOT EXISTS app_package_chunks (
    app_id TEXT NOT NULL,
    chunk_index INTEGER NOT NULL,
    data BLOB NOT NULL,
    byte_length INTEGER NOT NULL,
    PRIMARY KEY (app_id, chunk_index)
);

CREATE TABLE IF NOT EXISTS api_keys (
    id TEXT PRIMARY KEY,
    user_id TEXT,
    name TEXT,
    key_hash TEXT UNIQUE NOT NULL,
    prefix TEXT,
    status TEXT DEFAULT 'active',
    permissions TEXT,
    expires_at TEXT,
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_api_keys_key_hash ON api_keys(key_hash);
CREATE INDEX IF NOT EXISTS idx_api_keys_status ON api_keys(status);

CREATE TABLE IF NOT EXISTS user_tokens (
    id TEXT PRIMARY KEY,
    user_id TEXT,
    name TEXT,
    token_hash TEXT UNIQUE NOT NULL,
    prefix TEXT,
    quota INTEGER DEFAULT 0,
    used_quota INTEGER DEFAULT 0,
    models TEXT DEFAULT '["*"]',
    status TEXT DEFAULT 'active',
    expires_at TEXT,
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_user_tokens_user_id ON user_tokens(user_id);
CREATE INDEX IF NOT EXISTS idx_user_tokens_token_hash ON user_tokens(token_hash);

CREATE TABLE IF NOT EXISTS reviews (
    id TEXT PRIMARY KEY,
    app_id TEXT,
    user_id TEXT,
    author_name TEXT NOT NULL,
    author_role TEXT,
    stars INTEGER NOT NULL,
    text TEXT NOT NULL,
    status TEXT DEFAULT 'approved',
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_reviews_app_id ON reviews(app_id);
CREATE INDEX IF NOT EXISTS idx_reviews_created_at ON reviews(created_at);

CREATE TABLE IF NOT EXISTS system_releases (
    id TEXT PRIMARY KEY,
    version TEXT NOT NULL,
    title TEXT,
    date TEXT,
    build_hash TEXT,
    type TEXT DEFAULT 'feat',
    author TEXT,
    changes_json TEXT,
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_system_releases_date ON system_releases(date);

CREATE TABLE IF NOT EXISTS revoked_tokens (
    token_hash TEXT PRIMARY KEY,
    expires_at TEXT NOT NULL,
    revoked_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_revoked_tokens_expires ON revoked_tokens(expires_at);

CREATE TABLE IF NOT EXISTS login_attempts (
    ip_address TEXT PRIMARY KEY,
    fail_count INTEGER DEFAULT 0,
    locked_until TEXT,
    updated_at TEXT
);

CREATE TABLE IF NOT EXISTS audit_logs (
    id TEXT PRIMARY KEY,
    user_id TEXT,
    action TEXT NOT NULL,
    ip_address TEXT,
    user_agent TEXT,
    details TEXT,
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_audit_logs_created_at ON audit_logs(created_at);

CREATE TABLE IF NOT EXISTS security_events (
    id TEXT PRIMARY KEY,
    event_type TEXT NOT NULL,
    ip_address TEXT NOT NULL,
    severity TEXT DEFAULT 'warning',
    details TEXT,
    blocked_until TEXT,
    created_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_security_events_created_at ON security_events(created_at);
