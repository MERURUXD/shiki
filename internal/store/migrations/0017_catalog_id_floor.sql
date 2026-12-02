-- A client may still hold an ID after a chapter or manga is merged away.
-- Keep each catalog's high-water mark across deletions and restarts.
CREATE TABLE catalog_id_floor (
    kind TEXT PRIMARY KEY CHECK (kind IN ('manga', 'chapter')),
    id   INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

INSERT INTO catalog_id_floor (kind, id) VALUES
    ('manga', coalesce((SELECT max(id) FROM manga), 0)),
    ('chapter', coalesce((SELECT max(id) FROM chapter), 0));

CREATE TRIGGER manga_id_floor_raise AFTER DELETE ON manga WHEN OLD.id > 0
BEGIN
    UPDATE catalog_id_floor SET id = OLD.id WHERE kind = 'manga' AND id < OLD.id;
END;

CREATE TRIGGER chapter_id_floor_raise AFTER DELETE ON chapter WHEN OLD.id > 0
BEGIN
    UPDATE catalog_id_floor SET id = OLD.id WHERE kind = 'chapter' AND id < OLD.id;
END;
