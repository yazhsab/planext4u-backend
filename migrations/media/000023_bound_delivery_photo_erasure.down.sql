SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces) OR EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_requests) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound photo erasure history prevents rollback';
    END IF;
END $$;
DROP FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text),media.finish_bound_delivery_photo_erasure(uuid,uuid,integer,text,text,text,text,text),media.authorize_bound_delivery_photo_erasure_job(uuid,uuid,integer),
    media.claim_bound_delivery_photo_erasure(uuid,text,uuid,text,uuid,integer),media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text),
    media.bound_delivery_photo_retention_days(media.bound_delivery_photo_erasure_requests,media.bound_delivery_photo_erasure_approvals),media.lock_bound_delivery_photo_snapshot(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,text,uuid),
    media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text,uuid,text),media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text);
DROP TABLE media.bound_delivery_photo_erasure_jobs,media.bound_delivery_photo_erasure_approvals,media.bound_delivery_photo_erasure_requests,media.bound_delivery_photo_erasure_namespaces;
DROP FUNCTION media.protect_bound_delivery_photo_erasure_history();
REVOKE USAGE ON SCHEMA media FROM planext4u_media_bound_photo_erasure_runtime;
RESET ROLE;
