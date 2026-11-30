-- The icon an installed plugin ships, kept apart from its manifest so that
-- reading manifests does not carry it. NULL for none, and for plugins
-- installed before icons until their next update.
ALTER TABLE plugin ADD COLUMN icon BLOB;
