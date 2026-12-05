SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
LOCK TABLE media.assets,media.upload_sessions,media.processing_jobs,media.delivery_photo_storage_namespaces,media.delivery_photo_uploads IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM media.delivery_photo_storage_namespaces) OR EXISTS(SELECT 1 FROM media.delivery_photo_uploads) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo storage history prevents rollback';
    END IF;
END $$;
DROP FUNCTION media.read_delivery_photo_storage(uuid,text,uuid,uuid,uuid),media.close_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,uuid,text,text),
    media.finish_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,uuid,text,text,text,text,bigint),media.queue_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text),
    media.create_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz),media.delivery_photo_storage_namespace_ready(uuid,text,uuid,text),media.delivery_photo_storage_scope_required(uuid,text);
DROP VIEW media.delivery_photo_storage_guards_installed;
DROP TRIGGER delivery_photo_origin_required ON media.assets;
DROP TRIGGER delivery_photo_asset_scope_fence ON media.assets;
DROP TRIGGER protect_bound_delivery_photo_asset ON media.assets;
DROP TRIGGER protect_bound_delivery_photo_upload ON media.upload_sessions;
DROP TRIGGER protect_bound_delivery_photo_processing ON media.processing_jobs;
DROP TABLE media.delivery_photo_uploads,media.delivery_photo_storage_namespaces;
DROP FUNCTION media.fence_delivery_photo_storage_scope(),media.protect_delivery_photo_storage_history(),media.protect_bound_delivery_photo_asset(),media.protect_bound_delivery_photo_child(),media.require_delivery_photo_storage_origin();
RESET ROLE;
