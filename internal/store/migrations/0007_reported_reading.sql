-- Reading sessions reported by clients. A client may send a session again,
-- with a longer duration as it goes on or after an offline retry; the
-- start time identifies it, so it is stored once.
CREATE UNIQUE INDEX read_event_reported ON read_event (user_id, chapter_id, read_at) WHERE imported = 0;
