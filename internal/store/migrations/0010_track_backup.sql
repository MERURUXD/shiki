-- The Mihon backup entry a track record was imported from. Export writes it
-- back unchanged while the record still matches it, and keeps its unknown
-- fields when the record has changed since.
ALTER TABLE track ADD COLUMN backup BLOB;
