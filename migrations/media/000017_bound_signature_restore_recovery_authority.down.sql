SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.bound_signature_restore_recovery_requests,media.bound_signature_restore_recovery_scopes IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT FROM media.bound_signature_restore_recovery_requests)
        OR EXISTS (SELECT FROM media.bound_signature_restore_recovery_scopes) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound signature restore recovery authority prevents downgrade';
    END IF;
END $$;

DROP FUNCTION media.bound_delivery_signature_restore_recovery_status(uuid,text,text);
DROP FUNCTION media.enqueue_bound_delivery_signature_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text);
DROP FUNCTION media.bound_signature_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text);
DROP TABLE media.bound_signature_restore_recovery_requests,media.bound_signature_restore_recovery_scopes;
DROP FUNCTION media.protect_bound_signature_restore_recovery_history();
REVOKE USAGE ON SCHEMA media FROM planext4u_media_bound_restore_recovery_runtime;

RESET ROLE;
