-- A random id that names this server's data. Clients key their local copies
-- of server data (offline chapters, caches) by it, so a different server
-- behind the same address is never mistaken for this one. It lives in the
-- database, so a full server backup restores it along with the data it names.
CREATE TABLE instance (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    id        TEXT NOT NULL CHECK (length(id) = 32)
) STRICT;

INSERT INTO instance (singleton, id) VALUES (1, lower(hex(randomblob(16))));
