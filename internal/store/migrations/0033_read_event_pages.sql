-- Counting the pages read in a period visits only the sessions that
-- recorded pages. read_event_span finds every event of the period, and
-- each had to be looked up in the table to see that it has none: events
-- imported from a Mihon backup, one for every chapter read there, never
-- do. This index holds only the events with pages, so a library imported
-- from Mihon no longer costs a table lookup per chapter read in each
-- report. A report on one chapter, manga or work still goes through
-- read_event_chapter.
CREATE INDEX read_event_pages ON read_event (user_id, read_at) WHERE pages IS NOT NULL;
