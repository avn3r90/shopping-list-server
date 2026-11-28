-- 001_initial.sql: Initial schema for Shopping List offline-first server

CREATE TABLE IF NOT EXISTS sync_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    current_version INTEGER NOT NULL DEFAULT 0,
    min_available_version INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO sync_state (id, current_version, min_available_version)
VALUES (1, 0, 0);

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    created_at TEXT NOT NULL,
    disabled INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    platform TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    fcm_token TEXT,
    last_seen_at TEXT,
    revoked_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_devices_user_id ON devices(user_id);

CREATE TABLE IF NOT EXISTS invites (
    id TEXT PRIMARY KEY,
    invite_type TEXT NOT NULL CHECK (invite_type IN ('new_user', 'link_device')),
    target_user_id TEXT REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    token_hash TEXT NOT NULL UNIQUE,
    token_preview TEXT NOT NULL,
    created_by TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    redeemed_at TEXT
);

CREATE TABLE IF NOT EXISTS shopping_lists (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    sort_order INTEGER NOT NULL DEFAULT 0,
    deleted INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL,
    updated_by_user_id TEXT NOT NULL,
    updated_by_device_id TEXT NOT NULL,
    version INTEGER NOT NULL UNIQUE
);

CREATE INDEX IF NOT EXISTS idx_shopping_lists_version ON shopping_lists(version);

CREATE TABLE IF NOT EXISTS shopping_items (
    id TEXT PRIMARY KEY,
    list_id TEXT NOT NULL REFERENCES shopping_lists(id),
    name TEXT NOT NULL,
    quantity TEXT,
    checked INTEGER NOT NULL DEFAULT 0,
    deleted INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL,
    updated_by_user_id TEXT NOT NULL,
    updated_by_device_id TEXT NOT NULL,
    version INTEGER NOT NULL UNIQUE
);

CREATE INDEX IF NOT EXISTS idx_shopping_items_version ON shopping_items(version);
CREATE INDEX IF NOT EXISTS idx_shopping_items_list_id ON shopping_items(list_id);

CREATE TABLE IF NOT EXISTS idempotency_records (
    device_id TEXT NOT NULL,
    mutation_id TEXT NOT NULL,
    result_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (device_id, mutation_id)
);

CREATE INDEX IF NOT EXISTS idx_idempotency_created_at ON idempotency_records(created_at);
