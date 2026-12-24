-- Non-finite chapter numbers (±Inf) written before SyncYomi sync sanitized
-- them break JSON serialization for every user reading the shared chapter
-- catalog. Normalize them to -1 (unknown).
UPDATE chapter
SET number = -1
WHERE abs(number) = 9e999;
