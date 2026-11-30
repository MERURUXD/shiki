-- chapter.fetched_at now records when a chapter was first seen, as Mihon's
-- date_fetch does; a sync no longer moves it. Rows synced before this keep
-- their last-seen time, which only makes them look older than they are.
--
-- The updates feed walks chapters newest first and asks for the first
-- chapter batch of each manga.
CREATE INDEX chapter_fetched ON chapter (fetched_at, id);
CREATE INDEX chapter_manga_fetched ON chapter (manga_id, fetched_at);
