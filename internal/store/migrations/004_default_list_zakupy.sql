-- 004_default_list_zakupy.sql: Create permanent default shopping list "Zakupy"
-- and grant access to all active users on existing databases.

INSERT INTO shopping_lists (id, name, sort_order, deleted, updated_at, updated_by_user_id, updated_by_device_id, version)
VALUES (
    '00000000-0000-4000-8000-000000000100',
    'Zakupy',
    0,
    0,
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    '00000000-0000-0000-0000-000000000000',
    '00000000-0000-0000-0000-000000000000',
    (SELECT current_version + 1 FROM sync_state WHERE id = 1)
)
ON CONFLICT(id) DO UPDATE SET
    deleted = 0,
    version = (SELECT current_version + 1 FROM sync_state WHERE id = 1);

UPDATE sync_state
SET current_version = current_version + 1
WHERE id = 1;

INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
SELECT '00000000-0000-4000-8000-000000000100', id, 'member', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
FROM users
WHERE disabled = 0;
