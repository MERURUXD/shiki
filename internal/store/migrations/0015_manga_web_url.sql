-- The page of a manga on its site, for opening in a browser; '' when the
-- source does not say.
ALTER TABLE manga ADD COLUMN web_url TEXT NOT NULL DEFAULT '';
