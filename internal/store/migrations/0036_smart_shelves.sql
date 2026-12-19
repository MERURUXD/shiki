CREATE TABLE smart_shelf (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id          INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    revision         INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0),
    name             TEXT NOT NULL,
    position         INTEGER NOT NULL,
    match_mode       TEXT NOT NULL,
    rules            TEXT NOT NULL CHECK (json_valid(rules)),
    invalid_category INTEGER NOT NULL DEFAULT 0 CHECK (invalid_category IN (0, 1)),
    UNIQUE (user_id, id)
) STRICT;

CREATE INDEX smart_shelf_order ON smart_shelf (user_id, position, id);

-- Category IDs can be reused. Only an explicit save may bind the rules again.
CREATE TRIGGER smart_shelf_category_deleted AFTER DELETE ON category
BEGIN
    UPDATE smart_shelf SET invalid_category = 1, revision = revision + 1
    WHERE user_id = OLD.user_id AND invalid_category = 0 AND EXISTS (
        SELECT 1 FROM json_each(smart_shelf.rules)
        WHERE value ->> 'field' = 'category' AND value ->> 'number' = OLD.id
    );
END;
