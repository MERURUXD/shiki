-- Reading time sums every session in a period and takes the local sessions
-- of the same chapter off each imported one (counted_read_event). Both
-- lookups visited every event row: the period's events through
-- read_event_user, a chapter's events through read_event_chapter. These
-- indexes hold the columns those lookups read, which made the statistics
-- and the export of a library of a few thousand manga several times faster.
-- read_event_local leaves the imported events out of the second lookup.
-- read_event_span starts with the columns of read_event_user and replaces
-- it; read_event_chapter keeps its leading columns and gains the ones the
-- sums read, so a chapter's events are still found through it rather than
-- through read_event_span.
CREATE INDEX read_event_span ON read_event (user_id, read_at, chapter_id, imported, duration_ms);
CREATE INDEX read_event_local ON read_event (user_id, chapter_id, read_at, duration_ms) WHERE imported = 0;
DROP INDEX read_event_user;
DROP INDEX read_event_chapter;
CREATE INDEX read_event_chapter ON read_event (user_id, chapter_id, read_at, imported, duration_ms);
