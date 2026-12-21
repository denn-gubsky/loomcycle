-- 0182_surface_media.down.sql — drop RFC IR P1's surface media store: pinned
-- pictures are gone and surfaces naming them show nothing.
DROP TABLE IF EXISTS surface_media_usage;
DROP TABLE IF EXISTS surface_media_refs;
DROP TABLE IF EXISTS surface_media;
