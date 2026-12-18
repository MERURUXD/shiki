-- SQLite may reuse category ids after deletion. A new category must never
-- inherit the previous one's identity, even while a merge is in flight.
ALTER TABLE category ADD COLUMN sync_id INTEGER;
UPDATE category SET sync_id = random() WHERE sync_id IS NULL;
CREATE UNIQUE INDEX category_sync_id ON category(user_id, sync_id);
CREATE TRIGGER category_sync_id_assign AFTER INSERT ON category WHEN NEW.sync_id IS NULL
BEGIN
    UPDATE category SET sync_id = random() WHERE id = NEW.id;
END;

CREATE TABLE syncyomi (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    scope BLOB NOT NULL,
    device TEXT NOT NULL,
    active INTEGER NOT NULL,
    cursor INTEGER NOT NULL DEFAULT 0,
    pending INTEGER NOT NULL DEFAULT 0,
    state BLOB,
    PRIMARY KEY (user_id, scope)
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX syncyomi_active ON syncyomi(user_id) WHERE active = 1;

-- Keep action times across offline edits. Only explicit removals of
-- previously synced keys are sent. Losing an alias is never a removal.
CREATE TABLE syncyomi_removal (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id INTEGER NOT NULL,
    scope BLOB NOT NULL,
    kind TEXT NOT NULL,
    key TEXT NOT NULL,
    at INTEGER NOT NULL,
    FOREIGN KEY (user_id, scope) REFERENCES syncyomi(user_id, scope) ON DELETE CASCADE
) STRICT;
CREATE INDEX syncyomi_queue ON syncyomi_removal(user_id, scope, id);

CREATE TRIGGER syncyomi_unfavorite AFTER DELETE ON library_entry
WHEN EXISTS (SELECT 1 FROM syncyomi WHERE user_id = OLD.user_id AND active)
BEGIN
    INSERT INTO syncyomi_removal(user_id, scope, kind, key, at)
    SELECT s.user_id, s.scope, 'manga', a.mihon_id || '|' || m.url, unixepoch()
    FROM syncyomi s JOIN manga m ON m.id = OLD.manga_id JOIN source_alias a ON a.source_id = m.source_id
    WHERE s.user_id = OLD.user_id AND s.active AND a.chapter_url_rule = '';
END;

CREATE TRIGGER syncyomi_history AFTER UPDATE OF last_read_at ON chapter_state
WHEN OLD.last_read_at IS NOT NULL AND NEW.last_read_at IS NULL
BEGIN
    INSERT INTO syncyomi_removal(user_id, scope, kind, key, at)
    SELECT s.user_id, s.scope, 'history', a.mihon_id || '|' || m.url || char(31) || c.url, unixepoch()
    FROM syncyomi s JOIN chapter c ON c.id = OLD.chapter_id JOIN manga m ON m.id = c.manga_id
    JOIN source_alias a ON a.source_id = m.source_id
    WHERE s.user_id = OLD.user_id AND s.active AND a.chapter_url_rule = '';
END;

CREATE TRIGGER syncyomi_category AFTER DELETE ON category
BEGIN
    INSERT INTO syncyomi_removal(user_id, scope, kind, key, at)
    SELECT user_id, scope, 'category', OLD.sync_id, unixepoch() FROM syncyomi
    WHERE user_id = OLD.user_id AND active;
END;
