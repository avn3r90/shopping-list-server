-- 005_private_lists.sql: Add per-list privacy flag so private lists remain visible
-- only to their creator's devices even when HOUSEHOLD_SHARED is enabled.

ALTER TABLE shopping_lists
ADD COLUMN is_private INTEGER NOT NULL DEFAULT 0;
