-- Shared catalog: no user columns. Times are unix milliseconds.

CREATE TABLE source (
    id   INTEGER PRIMARY KEY,
    key  TEXT    NOT NULL UNIQUE,
    kind TEXT    NOT NULL CHECK (kind IN ('plugin', 'foreign')),
    name TEXT    NOT NULL,
    lang TEXT    NOT NULL DEFAULT ''
) STRICT;

-- Every Mihon source id a source answers to; one Mihon id maps to one source.
CREATE TABLE source_alias (
    mihon_id  INTEGER PRIMARY KEY,
    source_id INTEGER NOT NULL REFERENCES source (id)
) STRICT;

CREATE TABLE manga (
    id              INTEGER PRIMARY KEY,
    source_id       INTEGER NOT NULL REFERENCES source (id),
    url             TEXT    NOT NULL,
    title           TEXT    NOT NULL,
    author          TEXT    NOT NULL DEFAULT '',
    artist          TEXT    NOT NULL DEFAULT '',
    description     TEXT    NOT NULL DEFAULT '',
    genres          TEXT    NOT NULL DEFAULT '[]', -- JSON array of strings
    status          INTEGER NOT NULL DEFAULT 0,
    thumbnail_url   TEXT    NOT NULL DEFAULT '',
    initialized     INTEGER NOT NULL DEFAULT 0,
    update_strategy INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    fetched_at      INTEGER,
    UNIQUE (source_id, url)
) STRICT;

CREATE TABLE chapter (
    id            INTEGER PRIMARY KEY,
    manga_id      INTEGER NOT NULL REFERENCES manga (id),
    url           TEXT    NOT NULL,
    name          TEXT    NOT NULL,
    scanlator     TEXT    NOT NULL DEFAULT '',
    number        REAL    NOT NULL DEFAULT -1,
    source_order  INTEGER NOT NULL DEFAULT 0,
    uploaded_at   INTEGER,
    fetched_at    INTEGER NOT NULL,
    missing_since INTEGER,
    page_count    INTEGER,
    UNIQUE (manga_id, url)
) STRICT;

-- Per-user data. Every table carries user_id; composite foreign keys keep a
-- user's rows from pointing at another user's rows.

CREATE TABLE users (
    id            INTEGER PRIMARY KEY,
    name          TEXT    NOT NULL UNIQUE COLLATE NOCASE,
    role          TEXT    NOT NULL CHECK (role IN ('admin', 'user')),
    password_hash TEXT,
    is_local      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
) STRICT;

-- At most one implicit local user (embedded mode).
CREATE UNIQUE INDEX users_one_local ON users (is_local) WHERE is_local = 1;

CREATE TABLE library_entry (
    user_id  INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    manga_id INTEGER NOT NULL REFERENCES manga (id),
    added_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, manga_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE category (
    id         INTEGER PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name       TEXT    NOT NULL,
    sort       INTEGER NOT NULL,
    flags      INTEGER NOT NULL DEFAULT 0,
    UNIQUE (user_id, name),
    UNIQUE (user_id, id)
) STRICT;

-- Manga in no category belong to the implicit default category.
CREATE TABLE category_manga (
    user_id     INTEGER NOT NULL,
    category_id INTEGER NOT NULL,
    manga_id    INTEGER NOT NULL,
    PRIMARY KEY (user_id, category_id, manga_id),
    FOREIGN KEY (user_id, category_id) REFERENCES category (user_id, id) ON DELETE CASCADE,
    FOREIGN KEY (user_id, manga_id) REFERENCES library_entry (user_id, manga_id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE chapter_state (
    user_id      INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chapter_id   INTEGER NOT NULL REFERENCES chapter (id),
    read         INTEGER NOT NULL DEFAULT 0,
    bookmarked   INTEGER NOT NULL DEFAULT 0,
    last_page    INTEGER NOT NULL DEFAULT 0,
    last_read_at INTEGER,
    updated_at   INTEGER NOT NULL,
    PRIMARY KEY (user_id, chapter_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX chapter_state_history ON chapter_state (user_id, last_read_at) WHERE last_read_at IS NOT NULL;

-- Generic per-user key/value store. target_id is 0 for the global scope.
CREATE TABLE user_meta (
    user_id   INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    scope     TEXT    NOT NULL CHECK (scope IN ('global', 'manga', 'chapter', 'category')),
    target_id INTEGER NOT NULL,
    key       TEXT    NOT NULL,
    value     TEXT    NOT NULL,
    PRIMARY KEY (user_id, scope, target_id, key)
) STRICT, WITHOUT ROWID;
