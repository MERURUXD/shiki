-- 0016 created user_id_floor without STRICT, the one table that missed it.
-- Rebuild it with its row; the trigger goes with the old table.
DROP TRIGGER user_id_floor_raise;
CREATE TABLE user_id_floor_strict (id INTEGER NOT NULL) STRICT;
INSERT INTO user_id_floor_strict (id) SELECT coalesce(CAST(max(id) AS INTEGER), 0) FROM user_id_floor;
DROP TABLE user_id_floor;
ALTER TABLE user_id_floor_strict RENAME TO user_id_floor;
CREATE TRIGGER user_id_floor_raise AFTER DELETE ON users
BEGIN
    UPDATE user_id_floor SET id = max(id, OLD.id);
END;
