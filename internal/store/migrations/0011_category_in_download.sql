-- Whether new chapters of a category's manga are downloaded automatically,
-- as Suwayomi's includeInDownload: if any category is included, only manga
-- in an included one are, and manga in an excluded one never are.
ALTER TABLE category ADD COLUMN in_download TEXT NOT NULL DEFAULT 'unset'
    CHECK (in_download IN ('unset', 'include', 'exclude'));
