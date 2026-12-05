SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
LOCK TABLE media.bound_photo_restore_recovery_scopes,media.bound_photo_restore_recovery_requests,media.bound_photo_restore_recovery_leases IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS(SELECT FROM media.bound_photo_restore_recovery_scopes) OR EXISTS(SELECT FROM media.bound_photo_restore_recovery_requests)
        OR EXISTS(SELECT FROM media.bound_photo_restore_recovery_leases) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound photo restore recovery history prevents downgrade';
    END IF;
END $$;
DROP FUNCTION media.authorize_bound_delivery_photo_restore_recovery(text,uuid,integer);
DROP FUNCTION media.claim_bound_delivery_photo_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer);
DROP FUNCTION media.bound_delivery_photo_restore_recovery_status(uuid,text,text);
DROP FUNCTION media.enqueue_bound_delivery_photo_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text);
DROP FUNCTION media.lock_bound_photo_restore_recovery_source(text,timestamptz,integer);
DROP FUNCTION media.bound_photo_restore_recovery_reservation_record(
    media.bound_photo_restore_recovery_requests,media.bound_delivery_photo_restore_sessions,media.bound_delivery_photo_restore_items,media.assets,media.delivery_photo_uploads);
DROP FUNCTION media.lock_bound_photo_restore_recovery_context(
    uuid,text,uuid,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz,timestamptz,integer);
DROP FUNCTION media.bound_photo_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text);
DROP FUNCTION media.bound_photo_restore_recovery_ready();
DROP TABLE media.bound_photo_restore_recovery_leases,media.bound_photo_restore_recovery_requests,media.bound_photo_restore_recovery_scopes;
DROP FUNCTION media.protect_bound_photo_restore_recovery_history();
REVOKE USAGE ON SCHEMA media FROM planext4u_media_bound_photo_restore_recovery_runtime;
RESET ROLE;
