-- A user's login to a tracker (AniList, Bangumi...), keyed by Mihon's
-- tracker ids. The tokens are the tracker's credentials: never returned by
-- the API, never logged, and left out of server backups.
CREATE TABLE tracker_login (
    user_id       INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    tracker       INTEGER NOT NULL,
    -- remote_user is what the tracker's API calls the user by; username
    -- is for showing.
    remote_user   TEXT    NOT NULL,
    username      TEXT    NOT NULL,
    access_token  TEXT    NOT NULL,
    refresh_token TEXT    NOT NULL DEFAULT '',
    expires_at    INTEGER,
    -- expired is set when the tracker refused the token; only logging in
    -- again clears it.
    expired       INTEGER NOT NULL DEFAULT 0,
    -- score_format is the user's own scoring scale on trackers that let
    -- users choose one.
    score_format  TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (user_id, tracker)
) STRICT, WITHOUT ROWID;

-- A manga of a user's bound to an entry on a tracker, with the progress
-- last seen there. Scores are on the tracker's own scale. started_at and
-- finished_at are calendar days, stored as their UTC midnight.
CREATE TABLE track (
    id                INTEGER PRIMARY KEY,
    user_id           INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    manga_id          INTEGER NOT NULL REFERENCES manga (id),
    tracker           INTEGER NOT NULL,
    remote_id         INTEGER NOT NULL,
    library_id        INTEGER NOT NULL DEFAULT 0,
    title             TEXT    NOT NULL DEFAULT '',
    url               TEXT    NOT NULL DEFAULT '',
    status            INTEGER NOT NULL DEFAULT 0,
    last_chapter_read REAL    NOT NULL DEFAULT 0,
    total_chapters    INTEGER NOT NULL DEFAULT 0,
    score             REAL    NOT NULL DEFAULT 0,
    started_at        INTEGER,
    finished_at       INTEGER,
    private           INTEGER NOT NULL DEFAULT 0,
    UNIQUE (user_id, manga_id, tracker)
) STRICT;

CREATE INDEX track_manga ON track (manga_id);
