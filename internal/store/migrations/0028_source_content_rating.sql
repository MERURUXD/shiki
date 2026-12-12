ALTER TABLE source ADD COLUMN content_rating TEXT NOT NULL DEFAULT 'safe'
    CHECK (content_rating IN ('safe', 'mixed', 'adult'));

UPDATE source SET content_rating = 'mixed' WHERE nsfw <> 0;
