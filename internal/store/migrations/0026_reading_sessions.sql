ALTER TABLE read_event ADD COLUMN session_id TEXT;
ALTER TABLE read_event ADD COLUMN ended_at INTEGER;
ALTER TABLE read_event ADD COLUMN completed_at INTEGER;
ALTER TABLE read_event ADD COLUMN page_count INTEGER;
ALTER TABLE read_event ADD COLUMN pages TEXT;
-- Keep both inputs so a later end can bound legacy time without capping modern reports.
ALTER TABLE read_event ADD COLUMN reported_duration_ms INTEGER;
ALTER TABLE read_event ADD COLUMN legacy_duration_ms INTEGER;
-- Prior chapter IDs remain valid for offline retries after catalog moves.
ALTER TABLE read_event ADD COLUMN prior_chapters TEXT;

DROP INDEX read_event_reported;
CREATE UNIQUE INDEX read_event_reported ON read_event (user_id, chapter_id, read_at)
    WHERE imported = 0 AND session_id IS NULL;
CREATE UNIQUE INDEX read_event_session ON read_event (user_id, session_id) WHERE session_id IS NOT NULL;
CREATE INDEX read_event_completed ON read_event (user_id, completed_at) WHERE completed_at IS NOT NULL;
