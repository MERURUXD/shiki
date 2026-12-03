-- A failed try that will be retried keeps the row queued, with the error,
-- until retry_at; NULL when nothing waits.
ALTER TABLE download ADD COLUMN retry_at INTEGER;
