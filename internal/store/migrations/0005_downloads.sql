-- Downloaded and queued chapters. Shared like the chapters themselves. The
-- row is the truth: a file without a done row is leftover and is swept.
-- file is chosen once per download and moves with the row when chapters
-- merge, so the name never has to follow a chapter id.
CREATE TABLE download (
    chapter_id   INTEGER PRIMARY KEY REFERENCES chapter (id),
    state        TEXT    NOT NULL CHECK (state IN ('queued', 'downloading', 'done', 'failed')),
    position     INTEGER NOT NULL, -- queue order, ascending
    file         TEXT    NOT NULL DEFAULT '', -- under the downloads directory, once done
    pages        INTEGER NOT NULL DEFAULT 0,
    size         INTEGER NOT NULL DEFAULT 0,
    tries        INTEGER NOT NULL DEFAULT 0,
    error        TEXT    NOT NULL DEFAULT '',
    queued_at    INTEGER NOT NULL,
    completed_at INTEGER
) STRICT;

CREATE INDEX download_queue ON download (state, position);
