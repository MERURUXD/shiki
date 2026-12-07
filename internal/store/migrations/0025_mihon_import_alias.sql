-- Unlike a normal alias, a compatibility alias must not be chosen for export.
ALTER TABLE source_alias ADD COLUMN chapter_url_rule TEXT NOT NULL DEFAULT '';
