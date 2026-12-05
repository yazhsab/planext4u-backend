SET ROLE planext4u_media_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM media.assets WHERE purpose='HOME_LISTING') THEN RAISE EXCEPTION 'home image references must be archived before rollback'; END IF; END $$;
ALTER TABLE media.assets DROP CONSTRAINT media_assets_purpose_valid;
ALTER TABLE media.assets ADD CONSTRAINT media_assets_purpose_valid CHECK(purpose IN ('AVATAR','CATALOG_IMAGE','COMPLETION_PROOF','IDENTITY_DOCUMENT','SOCIAL_IMAGE','SOCIAL_VIDEO','SOCIAL_VOICE','CLASSIFIED_IMAGE','DELIVERY_PHOTO','DELIVERY_SIGNATURE','SERVICE_COMPLETION'));
ALTER TABLE media.assets DROP COLUMN processed_at;
RESET ROLE;
