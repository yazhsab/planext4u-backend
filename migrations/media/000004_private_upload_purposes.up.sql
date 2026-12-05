SET ROLE planext4u_media_owner;
ALTER TABLE media.assets DROP CONSTRAINT media_assets_purpose_valid;
ALTER TABLE media.assets ADD CONSTRAINT media_assets_purpose_valid CHECK (purpose IN ('AVATAR','CATALOG_IMAGE','COMPLETION_PROOF','IDENTITY_DOCUMENT','SOCIAL_IMAGE','SOCIAL_VIDEO','SOCIAL_VOICE','CLASSIFIED_IMAGE','DELIVERY_PHOTO','DELIVERY_SIGNATURE'));
ALTER TABLE media.assets DROP CONSTRAINT assets_size_bytes_check;
ALTER TABLE media.assets ADD CONSTRAINT media_assets_size_bytes_check CHECK (size_bytes BETWEEN 1 AND 104857600);
ALTER TABLE media.assets ADD COLUMN resource_id text;
ALTER TABLE media.assets ADD CONSTRAINT media_assets_resource_valid CHECK ((purpose IN ('DELIVERY_PHOTO','DELIVERY_SIGNATURE') AND resource_id IS NOT NULL AND resource_id ~ '^[A-Za-z0-9._:-]{1,128}$') OR (purpose NOT IN ('DELIVERY_PHOTO','DELIVERY_SIGNATURE') AND resource_id IS NULL));
RESET ROLE;
