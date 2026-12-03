ALTER TABLE chapter_state ADD COLUMN history_residue BLOB;

CREATE TABLE mihon_orphan_history (
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    manga_id INTEGER NOT NULL REFERENCES manga (id),
    url      TEXT    NOT NULL,
    data     BLOB    NOT NULL,
    PRIMARY KEY (user_id, manga_id, url)
) STRICT, WITHOUT ROWID;

-- Mihon's ID identifies the backup entry even if Shiki has no source for it
-- or uses another ID to export manga from the same plugin.
CREATE TABLE mihon_source_residue (
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    mihon_id INTEGER NOT NULL,
    name     TEXT    NOT NULL,
    data     BLOB    NOT NULL,
    PRIMARY KEY (user_id, mihon_id)
) STRICT, WITHOUT ROWID;
