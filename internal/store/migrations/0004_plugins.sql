-- Plugin repositories, pinned to the ed25519 key the admin added them with.
CREATE TABLE plugin_repo (
    id         INTEGER PRIMARY KEY,
    url        TEXT    NOT NULL UNIQUE,
    name       TEXT    NOT NULL DEFAULT '',
    public_key BLOB    NOT NULL,
    index_json BLOB,             -- last verified index
    fetched_at INTEGER,
    added_at   INTEGER NOT NULL
) STRICT;

-- Installed plugins. repo_id is NULL for plugins installed from a file. A
-- plugin stays bound to its repository: updates must come from it.
CREATE TABLE plugin (
    id           TEXT    PRIMARY KEY,
    repo_id      INTEGER REFERENCES plugin_repo (id),
    version      TEXT    NOT NULL,
    sha256       TEXT    NOT NULL,
    manifest     TEXT    NOT NULL, -- JSON
    installed_at INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
) STRICT;

-- The plugin serving a source; NULL once it is uninstalled or no longer
-- declares the source, which keeps the source and its manga readable.
ALTER TABLE source ADD COLUMN plugin_id TEXT REFERENCES plugin (id) ON DELETE SET NULL;

ALTER TABLE source ADD COLUMN nsfw INTEGER NOT NULL DEFAULT 0;

CREATE INDEX source_plugin ON source (plugin_id);

-- Admin-set source preferences. Bound to the source, and deleted when its
-- plugin is uninstalled, so another plugin taking the key over starts clean.
CREATE TABLE source_setting (
    source_id INTEGER NOT NULL REFERENCES source (id),
    key       TEXT    NOT NULL,
    value     TEXT    NOT NULL,
    PRIMARY KEY (source_id, key)
) STRICT, WITHOUT ROWID;
