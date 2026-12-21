-- Add the account-owned shelf fields. smart_shelf remains a separate entity.
-- favorite and later are reserved for moving those work marks onto shelves.
ALTER TABLE category ADD COLUMN preset_key TEXT NOT NULL DEFAULT ''
    CHECK (preset_key IN ('', 'favorite', 'later', 'discarded'));
ALTER TABLE category ADD COLUMN show_in_bar INTEGER NOT NULL DEFAULT 1
    CHECK (show_in_bar IN (0, 1));
ALTER TABLE category ADD COLUMN allow_outside_library INTEGER NOT NULL DEFAULT 0
    CHECK (allow_outside_library IN (0, 1));
ALTER TABLE category ADD COLUMN shelf_policy TEXT NOT NULL DEFAULT '{}'
    CHECK (json_valid(shelf_policy) AND json_type(shelf_policy) = 'object');
ALTER TABLE category ADD COLUMN revision INTEGER NOT NULL DEFAULT 1
    CHECK (revision > 0);
CREATE UNIQUE INDEX category_preset ON category(user_id, preset_key)
    WHERE preset_key <> '';

ALTER TABLE category_manga ADD COLUMN added_at INTEGER NOT NULL DEFAULT 0;
-- Existing memberships have no join time of their own; use the library's.
UPDATE category_manga SET added_at = coalesce((
    SELECT l.added_at FROM library_entry l
    WHERE l.user_id = category_manga.user_id AND l.manga_id = category_manga.manga_id), 0);

CREATE TABLE category_external_manga (
    user_id INTEGER NOT NULL,
    category_id INTEGER NOT NULL,
    manga_id INTEGER NOT NULL,
    added_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, category_id, manga_id),
    FOREIGN KEY (user_id, category_id) REFERENCES category(user_id, id) ON DELETE CASCADE,
    FOREIGN KEY (manga_id) REFERENCES manga(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX category_external_manga_user ON category_external_manga(user_id, manga_id);

-- Library membership is the boundary between the two category member tables.
CREATE TRIGGER category_external_to_internal AFTER INSERT ON library_entry
BEGIN
    INSERT OR IGNORE INTO category_manga(user_id, category_id, manga_id, added_at)
    SELECT e.user_id, e.category_id, NEW.manga_id, e.added_at
    FROM category_external_manga e
    WHERE e.user_id=NEW.user_id AND e.manga_id=NEW.manga_id;
    DELETE FROM category_external_manga
    WHERE user_id=NEW.user_id AND manga_id=NEW.manga_id;
END;
CREATE TRIGGER category_internal_to_external BEFORE DELETE ON library_entry
BEGIN
    INSERT INTO category_external_manga(user_id, category_id, manga_id, added_at)
    SELECT cm.user_id, cm.category_id, OLD.manga_id, cm.added_at
    FROM category_manga cm JOIN category c
      ON c.user_id=cm.user_id AND c.id=cm.category_id
    WHERE true AND cm.user_id=OLD.user_id AND cm.manga_id=OLD.manga_id
      AND c.allow_outside_library=1
    ON CONFLICT (user_id, category_id, manga_id) DO UPDATE SET added_at = min(added_at, excluded.added_at);
END;

-- Promote the lowest existing sukimi.shelf category. Other marked categories
-- contribute members to it and remain ordinary categories for rollback.
WITH marked AS (
    SELECT c.user_id, c.id FROM category c JOIN user_meta m
      ON m.user_id=c.user_id AND m.scope='category' AND m.target_id=c.id
    WHERE m.key='sukimi.shelf'
), chosen AS (SELECT user_id, min(id) id FROM marked GROUP BY user_id)
UPDATE category SET preset_key='discarded', in_update='exclude', in_download='exclude'
WHERE (user_id, id) IN (SELECT user_id, id FROM chosen);
INSERT OR IGNORE INTO category_manga(user_id, category_id, manga_id, added_at)
SELECT m.user_id, ch.id, cm.manga_id, cm.added_at
FROM (SELECT c.user_id, c.id FROM category c JOIN user_meta m
      ON m.user_id=c.user_id AND m.scope='category' AND m.target_id=c.id
      WHERE m.key='sukimi.shelf') m
JOIN (SELECT c.user_id, min(c.id) id FROM category c JOIN user_meta m
      ON m.user_id=c.user_id AND m.scope='category' AND m.target_id=c.id
      WHERE m.key='sukimi.shelf' GROUP BY c.user_id) ch ON ch.user_id=m.user_id
JOIN category_manga cm ON cm.user_id=m.user_id AND cm.category_id=m.id
WHERE m.id <> ch.id;
