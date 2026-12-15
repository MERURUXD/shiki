-- Reading times outside the years 0 to 9999 in UTC are refused when written
-- and clamped when read, but ones stored before that stayed: such a chapter
-- showed 9999-12-31 as its last read forever, and no later read replaced it.
-- They hold no real time, so they become unknown. Read, bookmark and page
-- stay; updated_at moves forward so clients see the change.
-- read_event.read_at is NOT NULL. An imported event with such a time stays
-- as it is: its duration still counts toward all-time reading, and the
-- clamp keeps it readable.
UPDATE chapter_state
SET last_read_at = NULL,
    updated_at = max(updated_at, CAST(unixepoch('subsec') * 1000 AS INTEGER))
WHERE last_read_at < -62167219200000 OR last_read_at > 253402300799999;
