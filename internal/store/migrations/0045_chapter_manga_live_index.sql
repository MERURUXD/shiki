-- Partial covering index on live chapters to let summary aggregations count
-- chapters, compute latest_fetched_at/latest_uploaded_at, and locate the first
-- unread chapter in (source_order DESC, id DESC) order without table lookups or
-- temporary B-tree sorting. Including missing_since (always NULL here, 1 byte
-- serial type) lets SQLite's planner treat the partial index as covering.
CREATE INDEX chapter_manga_live ON chapter (manga_id, source_order DESC, id DESC, fetched_at, uploaded_at, missing_since)
WHERE missing_since IS NULL;
