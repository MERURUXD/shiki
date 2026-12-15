-- Finding who has a manga in their library (the users to download a
-- refresh's new chapters for, the streams to tell of a change to shared
-- manga, the users whose reading deletes a download, merging two manga)
-- and the foreign key check when a manga is deleted all looked up
-- library_entry by manga alone, which its primary key, led by user_id,
-- cannot search, so each scanned every user's library. The index holds
-- user_id too (the table has no rowid), so these lookups read only it.
CREATE INDEX library_entry_manga ON library_entry (manga_id);
