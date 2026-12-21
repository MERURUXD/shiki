CREATE TABLE preset_dismissed (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    preset_key TEXT NOT NULL CHECK (preset_key IN ('favorite', 'later', 'discarded')),
    PRIMARY KEY (user_id, preset_key)
) STRICT, WITHOUT ROWID;

ALTER TABLE category ADD COLUMN icon TEXT NOT NULL DEFAULT '';
ALTER TABLE smart_shelf ADD COLUMN icon TEXT NOT NULL DEFAULT '';

-- New accounts, upgrades and explicit restores share the same defaults.
CREATE VIEW preset_defaults(preset_key, name, position, icon, policy, outside, inclusion) AS VALUES
    ('favorite', '特别关心', 0, 'star', '{"quickButton":true,"pinFirst":true,"updateNotification":true}', 1, 'unset'),
    ('later', '稍后再看', 1, 'clock-plus', '{"removeAfterRead":true}', 1, 'unset'),
    ('discarded', '弃置', 2, 'archive', '{}', 0, 'exclude');

UPDATE category SET icon = d.icon, shelf_policy = json_patch(d.policy, category.shelf_policy)
FROM preset_defaults d WHERE category.preset_key = d.preset_key;

UPDATE smart_shelf SET icon = 'eye-off' WHERE system_key = 'nsfw';

DROP TRIGGER smart_shelf_new_user;
CREATE TRIGGER smart_shelf_new_user AFTER INSERT ON users
BEGIN
    INSERT INTO smart_shelf (user_id, name, position, match_mode, rules, system_key, policy, icon)
    VALUES (NEW.id, 'NSFW', 0, 'all', '[{"field":"nsfw","op":"is","number":0,"text":""}]', 'nsfw',
        '{"updateNotification":false,"showOnHome":false,"showContinueReading":false,"showUnreadCount":false,"blurCovers":true,"hideFromHome":true,"removeAfterRead":false}', 'eye-off');

    INSERT INTO category (user_id, name, sort, preset_key, icon, shelf_policy, allow_outside_library, in_update, in_download)
    SELECT NEW.id, name, position, preset_key, icon, policy, outside, inclusion, inclusion
    FROM preset_defaults ORDER BY position;

    -- Older Sukimi clients find their discard shelf by this category meta.
    INSERT INTO user_meta (user_id, scope, target_id, key, value)
    SELECT NEW.id, 'category', id, 'sukimi.shelf', '1'
    FROM category WHERE user_id = NEW.id AND preset_key = 'discarded';
END;

DROP TRIGGER smart_shelf_category_deleted;
CREATE TRIGGER smart_shelf_category_deleted AFTER DELETE ON category
BEGIN
    UPDATE smart_shelf SET invalid_category = 1, revision = revision + 1
    WHERE user_id = OLD.user_id AND invalid_category = 0 AND EXISTS (
        SELECT 1 FROM json_each(smart_shelf.rules)
        WHERE (value ->> 'field' = 'category' AND value ->> 'number' = OLD.id)
           OR (OLD.preset_key IN ('favorite', 'later') AND value ->> 'field' = OLD.preset_key)
    );
END;
