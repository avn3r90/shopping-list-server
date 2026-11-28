-- 002_list_members_and_ws_tickets.sql: Per-list membership (IDOR protection) & single-use WS tickets

CREATE TABLE IF NOT EXISTS list_members (
    list_id TEXT NOT NULL REFERENCES shopping_lists(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('owner', 'member')),
    added_at TEXT NOT NULL,
    PRIMARY KEY (list_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_list_members_user_id ON list_members(user_id);

INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
SELECT id, updated_by_user_id, 'owner', updated_at FROM shopping_lists;

CREATE TABLE IF NOT EXISTS ws_tickets (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    expires_at TEXT NOT NULL,
    used_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_ws_tickets_expires_at ON ws_tickets(expires_at);
