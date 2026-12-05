SET ROLE planext4u_media_owner;
-- Rollback deliberately fails if new-purpose assets still exist; do not silently
-- relabel private evidence or delete uploaded data.
ALTER TABLE media.assets DROP CONSTRAINT media_assets_purpose_valid;
ALTER TABLE media.assets ADD CONSTRAINT media_assets_purpose_valid CHECK (purpose IN ('AVATAR','CATALOG_IMAGE','COMPLETION_PROOF','IDENTITY_DOCUMENT'));
ALTER TABLE media.assets DROP CONSTRAINT media_assets_resource_valid;
ALTER TABLE media.assets DROP COLUMN resource_id;
ALTER TABLE media.assets DROP CONSTRAINT media_assets_size_bytes_check;
ALTER TABLE media.assets ADD CONSTRAINT assets_size_bytes_check CHECK (size_bytes BETWEEN 1 AND 52428800);
RESET ROLE;
