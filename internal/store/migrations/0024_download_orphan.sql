-- A finished download whose file an ordinary merge drops still takes space
-- until it is removed; a row here counts it until then. file is the name
-- under the downloads directory, so a file another row still claims is
-- never counted twice.
CREATE TABLE download_orphan (
    file TEXT    PRIMARY KEY,
    size INTEGER NOT NULL CHECK (size >= 0)
) STRICT;
