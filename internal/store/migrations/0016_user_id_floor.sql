-- User ids are never reused: whatever still holds a deleted user's id (a
-- running import, a finished job, an event stream) must not reach the
-- account that would get the id next. This holds the highest id deleted;
-- new users are numbered past it and past every live user.
CREATE TABLE user_id_floor (id INTEGER NOT NULL);
INSERT INTO user_id_floor (id) SELECT coalesce(max(id), 0) FROM users;
CREATE TRIGGER user_id_floor_raise AFTER DELETE ON users
BEGIN
    UPDATE user_id_floor SET id = max(id, OLD.id);
END;
