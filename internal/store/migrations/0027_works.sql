CREATE TABLE work (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision >= 1),
    UNIQUE (user_id, id)
) STRICT;

CREATE TABLE work_member (
    user_id    INTEGER NOT NULL,
    work_id    INTEGER NOT NULL,
    manga_id   INTEGER NOT NULL REFERENCES manga (id),
    is_primary INTEGER NOT NULL CHECK (is_primary IN (0, 1)),
    PRIMARY KEY (user_id, manga_id),
    FOREIGN KEY (user_id, work_id) REFERENCES work (user_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX work_member_work ON work_member (user_id, work_id, manga_id);
CREATE UNIQUE INDEX work_member_primary ON work_member (user_id, work_id) WHERE is_primary = 1;
CREATE INDEX work_member_manga ON work_member (manga_id);
