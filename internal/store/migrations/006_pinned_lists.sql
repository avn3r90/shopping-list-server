-- 006_pinned_lists.sql: Add per-list pin flag so pinned lists are protected
-- from automatic expiration pruning.

ALTER TABLE shopping_lists
ADD COLUMN is_pinned INTEGER NOT NULL DEFAULT 0;
