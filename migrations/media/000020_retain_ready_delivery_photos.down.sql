SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.assets,media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.assets WHERE purpose='DELIVERY_PHOTO'
        AND (status='READY' OR lifecycle_state='READY' OR ready_at IS NOT NULL
            OR processed_at IS NOT NULL OR private_processing_version IS NOT NULL)) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='cannot discard ready delivery photo retention';
    END IF;
END $$;
DROP TRIGGER protect_ready_delivery_photo_processing ON media.processing_jobs;
DROP TRIGGER protect_ready_delivery_photo_asset ON media.assets;
DROP FUNCTION media.protect_ready_delivery_photo_processing();
DROP FUNCTION media.protect_ready_delivery_photo_asset();

RESET ROLE;
