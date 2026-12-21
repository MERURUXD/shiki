ALTER TABLE smart_shelf ADD COLUMN policy TEXT NOT NULL DEFAULT '{}'
    CHECK (json_valid(policy) AND json_type(policy) = 'object');

UPDATE smart_shelf
SET policy = '{"updateNotification":false,"showOnHome":false,"showContinueReading":false,"showUnreadCount":false,"blurCovers":true,"hideFromHome":true,"removeAfterRead":false}'
WHERE system_key = 'nsfw';

DROP TRIGGER smart_shelf_new_user;
CREATE TRIGGER smart_shelf_new_user AFTER INSERT ON users
BEGIN
    INSERT INTO smart_shelf (user_id, name, position, match_mode, rules, system_key, policy)
    VALUES (NEW.id, 'NSFW', 0, 'all', '[{"field":"nsfw","op":"is","number":0,"text":""}]', 'nsfw',
        '{"updateNotification":false,"showOnHome":false,"showContinueReading":false,"showUnreadCount":false,"blurCovers":true,"hideFromHome":true,"removeAfterRead":false}');
END;
