-- The highest index sequence a repository has served (sources.Index), so
-- that an older index, still validly signed, is refused when it is replayed
-- in place of a newer one. 0 is a repository whose indexes have no sequence.
ALTER TABLE plugin_repo ADD COLUMN index_sequence INTEGER NOT NULL DEFAULT 0
    CHECK (index_sequence >= 0);
