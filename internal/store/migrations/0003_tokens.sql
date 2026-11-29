-- Bearer tokens, stored as SHA-256 digests. A refresh token rotates on use;
-- all tokens of a session share its session id so logout revokes them
-- together.
CREATE TABLE token (
    digest     BLOB    PRIMARY KEY,
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    session    BLOB    NOT NULL,
    kind       TEXT    NOT NULL CHECK (kind IN ('access', 'refresh')),
    expires_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX token_user ON token (user_id);
CREATE INDEX token_session ON token (session);
