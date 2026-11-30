-- When each user's library was last checked for new chapters: by their own
-- library update or by a scheduled one. Clients show it as "last checked".
ALTER TABLE users ADD COLUMN library_updated_at INTEGER;
