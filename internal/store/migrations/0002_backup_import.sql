-- Backup data Shiki does not model belongs to the user who imported it and
-- is written back on export. The blobs are raw protobuf fields.

CREATE TABLE manga_residue (
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    manga_id INTEGER NOT NULL REFERENCES manga (id),
    data     BLOB    NOT NULL,
    PRIMARY KEY (user_id, manga_id)
) STRICT, WITHOUT ROWID;

ALTER TABLE chapter_state ADD COLUMN residue BLOB;

ALTER TABLE category ADD COLUMN residue BLOB;

-- Backup-level fields: app and source preferences, extension stores,
-- server settings, fork additions. Latest import wins.
CREATE TABLE backup_residue (
    user_id     INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    data        BLOB    NOT NULL,
    imported_at INTEGER NOT NULL
) STRICT;

-- Reading sessions, for history durations and statistics. Imported events
-- are unique per (user, chapter, time) so importing twice adds nothing.
CREATE TABLE read_event (
    id          INTEGER PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chapter_id  INTEGER NOT NULL REFERENCES chapter (id),
    read_at     INTEGER NOT NULL,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    imported    INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX read_event_user ON read_event (user_id, read_at);
CREATE UNIQUE INDEX read_event_imported ON read_event (user_id, chapter_id, read_at) WHERE imported = 1;
