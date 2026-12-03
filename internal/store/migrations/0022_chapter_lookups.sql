-- What refers to a chapter is looked up by chapter id alone: before a
-- chapter a site moved to a new URL takes its predecessor's data over, when
-- chapters merge, and in the foreign key checks when one is deleted. The
-- keys and indexes of these tables lead with the user, so each lookup
-- scanned the table, every user's reading of the whole library with it.
CREATE INDEX chapter_state_chapter ON chapter_state (chapter_id);
CREATE INDEX read_event_by_chapter ON read_event (chapter_id);
CREATE INDEX user_meta_target ON user_meta (scope, target_id);
