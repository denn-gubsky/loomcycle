-- 0183_surface_media_parts.down.sql — drop RFC IR P2's media in parts. The
-- files held in parts go with it (surfaces naming them show nothing), and
-- the usage is what the pictures left behind add up to.
DELETE FROM surface_media_refs r USING surface_media m
    WHERE m.tenant_id = r.tenant_id AND m.sha256 = r.sha256 AND m.blob_id <> '';
DELETE FROM surface_media WHERE blob_id <> '';
UPDATE surface_media_usage u SET bytes = COALESCE(
    (SELECT SUM(m.size) FROM surface_media m WHERE m.tenant_id = u.tenant_id), 0);
DROP TABLE IF EXISTS surface_media_stages;
DROP TABLE IF EXISTS surface_media_parts;
ALTER TABLE surface_media DROP COLUMN IF EXISTS blob_id;
ALTER TABLE surface_media DROP COLUMN IF EXISTS duration_ms;
