-- Manual members of a smart shelf: include adds a card whatever its rules
-- say, exclude keeps it out. Rows are per manga; a card takes exclude from
-- any member over include.
CREATE TABLE smart_shelf_override (
    user_id  INTEGER NOT NULL,
    shelf_id INTEGER NOT NULL,
    manga_id INTEGER NOT NULL REFERENCES manga (id) ON DELETE CASCADE,
    mode     TEXT NOT NULL CHECK (mode IN ('include', 'exclude')),
    added_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, shelf_id, manga_id),
    FOREIGN KEY (user_id, shelf_id) REFERENCES smart_shelf (user_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX smart_shelf_override_manga ON smart_shelf_override (user_id, manga_id);
