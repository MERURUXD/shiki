-- 0 = ahead only, 1 = ordinary or update, 2 = explicitly kept.
-- Existing downloads retain their delete-after-read behavior.
ALTER TABLE download ADD COLUMN retention INTEGER NOT NULL DEFAULT 1 CHECK (retention BETWEEN 0 AND 2);

CREATE TABLE download_ahead (
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chapter_id INTEGER NOT NULL REFERENCES download (chapter_id) ON UPDATE CASCADE ON DELETE CASCADE,
    PRIMARY KEY (user_id, chapter_id)
) STRICT;

CREATE INDEX download_ahead_chapter ON download_ahead (chapter_id);

-- Includes account deletion. Running workers keep their claim until they
-- finish or return the chapter to the queue, including on restart.
CREATE TRIGGER download_ahead_release AFTER DELETE ON download_ahead
BEGIN
    DELETE FROM download WHERE chapter_id = OLD.chapter_id AND retention = 0
        AND state IN ('queued', 'failed')
        AND NOT EXISTS (SELECT 1 FROM download_ahead WHERE chapter_id = OLD.chapter_id);
END;

CREATE TRIGGER download_ahead_return AFTER UPDATE OF state ON download
WHEN OLD.state = 'downloading' AND NEW.retention = 0 AND NEW.state IN ('queued', 'failed')
    AND NOT EXISTS (SELECT 1 FROM download_ahead WHERE chapter_id = NEW.chapter_id)
BEGIN
    DELETE FROM download WHERE chapter_id = NEW.chapter_id;
END;
