-- Non-finite chapter numbers (±Inf) written before SyncYomi sync sanitized
-- them break JSON serialization for every user reading the shared chapter
-- catalog. Normalize them to -1 (unknown).
UPDATE chapter
SET number = -1
WHERE abs(number) = 9e999;

-- Timestamps outside [0, 253402300799999] (year 9999-12-31T23:59:59.999Z)
-- written before SyncYomi sync validated bounds would otherwise show as
-- 9999-12-31 or pin chapters to the top of Updates forever.
UPDATE chapter
SET fetched_at = 0
WHERE fetched_at < 0 OR fetched_at > 253402300799999;

UPDATE chapter
SET uploaded_at = NULL
WHERE uploaded_at <= 0 OR uploaded_at > 253402300799999;

-- Unknown library join times use the migration timestamp rather than 0 so
-- Updates (c.fetched_at > e.added_at) does not resurface historical chapters.
UPDATE library_entry
SET added_at = CAST(unixepoch('subsec') * 1000 AS INTEGER)
WHERE added_at < 0 OR added_at > 253402300799999;

UPDATE category_manga
SET added_at = CAST(unixepoch('subsec') * 1000 AS INTEGER)
WHERE added_at < 0 OR added_at > 253402300799999;
