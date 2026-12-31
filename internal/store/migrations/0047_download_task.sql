-- A cancelled chapter may be queued again by another reader. Existing rows
-- predate receipts and have no corresponding request to identify.
ALTER TABLE download ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
