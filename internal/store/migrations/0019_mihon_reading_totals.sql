-- Mihon stores a cumulative duration per chapter. Older Shiki versions
-- stored another total whenever the backup's last-read time changed.
DROP INDEX read_event_imported;

WITH snapshots AS MATERIALIZED (
    SELECT max(id) AS keep_id, max(read_at) AS last_read, max(duration_ms) AS duration
    FROM read_event WHERE imported = 1 GROUP BY user_id, chapter_id HAVING count(*) > 1
)
UPDATE read_event SET read_at = snapshots.last_read, duration_ms = snapshots.duration
FROM snapshots WHERE read_event.id = snapshots.keep_id;

DELETE FROM read_event WHERE imported = 1 AND id NOT IN (
    SELECT max(id) FROM read_event WHERE imported = 1 GROUP BY user_id, chapter_id
);

CREATE UNIQUE INDEX read_event_imported ON read_event (user_id, chapter_id) WHERE imported = 1;

-- A Shiki export includes its local sessions up to the exported read time.
-- Keep those sessions on their original dates and attribute only the
-- remaining imported time to the backup's last-read day.
CREATE VIEW counted_read_event AS
SELECT e.user_id, e.chapter_id, e.read_at, e.imported,
    CASE WHEN e.imported = 0 THEN e.duration_ms ELSE max(0, e.duration_ms - coalesce((
        SELECT sum(local.duration_ms) FROM read_event local
        WHERE local.user_id = e.user_id AND local.chapter_id = e.chapter_id
          AND local.imported = 0 AND local.read_at <= e.read_at
    ), 0)) END AS duration_ms
FROM read_event e;
