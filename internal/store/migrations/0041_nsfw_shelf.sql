-- A system shelf holds the NSFW state, which stays in the legacy meta keys
-- other clients sync. Its overrides write those keys, so it has no rows of
-- its own in smart_shelf_override.
ALTER TABLE smart_shelf ADD COLUMN system_key TEXT CHECK (system_key IN ('nsfw'));
CREATE UNIQUE INDEX smart_shelf_system ON smart_shelf (user_id, system_key)
    WHERE system_key IS NOT NULL;

INSERT INTO smart_shelf (user_id, name, position, match_mode, rules, system_key)
SELECT id, 'NSFW', 0, 'all', '[{"field":"nsfw","op":"is","number":0,"text":""}]', 'nsfw'
FROM users;

CREATE TRIGGER smart_shelf_new_user AFTER INSERT ON users
BEGIN
    INSERT INTO smart_shelf (user_id, name, position, match_mode, rules, system_key)
    VALUES (NEW.id, 'NSFW', 0, 'all', '[{"field":"nsfw","op":"is","number":0,"text":""}]', 'nsfw');
END;

CREATE TRIGGER smart_shelf_override_system BEFORE INSERT ON smart_shelf_override
WHEN (SELECT system_key FROM smart_shelf WHERE user_id = NEW.user_id AND id = NEW.shelf_id) IS NOT NULL
BEGIN
    SELECT RAISE(ABORT, 'system shelf overrides are stored as marks');
END;
