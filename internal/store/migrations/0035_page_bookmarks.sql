-- Like user_meta, a bookmark may refer to a chapter absent from the catalog.
CREATE TABLE page_bookmark (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chapter_id INTEGER NOT NULL,
    page       INTEGER NOT NULL CHECK (page >= 0),
    created_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE (user_id, chapter_id, page)
) STRICT;

CREATE INDEX page_bookmark_recent ON page_bookmark (user_id, created_at DESC, id DESC);
CREATE INDEX page_bookmark_chapter ON page_bookmark (chapter_id);
