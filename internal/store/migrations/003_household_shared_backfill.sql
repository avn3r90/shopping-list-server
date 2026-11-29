-- 003_household_shared_backfill.sql: Share existing lists across all active household members
-- and advance versions so existing clients pull newly shared lists on their next /sync.

INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
SELECT sl.id, u.id, 'member', sl.updated_at
FROM shopping_lists sl
CROSS JOIN users u
WHERE u.disabled = 0;

UPDATE shopping_lists
SET version = version + (SELECT current_version FROM sync_state WHERE id = 1);

UPDATE shopping_items
SET version = version + (SELECT current_version FROM sync_state WHERE id = 1);

UPDATE sync_state
SET current_version = COALESCE(
    (SELECT MAX(v) FROM (
        SELECT MAX(version) AS v FROM shopping_lists
        UNION ALL
        SELECT MAX(version) AS v FROM shopping_items
    )),
    current_version
)
WHERE id = 1;
