-- A saved chapter remains visible after it leaves the active queue.
-- Treat old rows without a completion time as the final cursor bucket.
CREATE INDEX download_completed ON download (coalesce(completed_at, 0) DESC, chapter_id DESC)
WHERE state = 'done' AND file <> '';
