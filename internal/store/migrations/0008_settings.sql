-- Settings are stored one JSON value per key, and only where they differ
-- from the default, so a default a later version changes still reaches
-- every setting nobody chose.
CREATE TABLE server_setting (
    key   TEXT NOT NULL PRIMARY KEY,
    value TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE user_setting (
    user_id INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    key     TEXT    NOT NULL,
    value   TEXT    NOT NULL,
    PRIMARY KEY (user_id, key)
) STRICT, WITHOUT ROWID;

-- Whether a category's manga take part in library updates of the whole
-- library, as in Mihon and Suwayomi.
ALTER TABLE category ADD COLUMN in_update TEXT NOT NULL DEFAULT 'unset'
    CHECK (in_update IN ('unset', 'include', 'exclude'));

-- When a server-wide scheduled task last started, to time the next run
-- across restarts.
CREATE TABLE task_run (
    name    TEXT    NOT NULL PRIMARY KEY,
    last_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
