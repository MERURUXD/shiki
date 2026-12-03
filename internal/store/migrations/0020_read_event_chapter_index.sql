-- The (user_id, chapter_id) indexes on read_event are partial, so a lookup
-- of a chapter's events that does not filter on imported cannot use them
-- and scans the user's whole history instead: an export did that for every
-- chapter it wrote.
CREATE INDEX read_event_chapter ON read_event (user_id, chapter_id, read_at);
