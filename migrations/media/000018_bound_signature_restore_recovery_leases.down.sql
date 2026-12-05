SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.bound_signature_restore_recovery_leases IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT FROM media.bound_signature_restore_recovery_leases) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound signature restore recovery lease history prevents downgrade';
    END IF;
END $$;

DROP FUNCTION media.authorize_bound_delivery_signature_restore_recovery(text,uuid,integer);
DROP FUNCTION media.claim_bound_delivery_signature_restore_recovery(
    uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer);
DROP FUNCTION media.lock_bound_signature_restore_recovery_source(text,timestamptz,integer);
DROP TABLE media.bound_signature_restore_recovery_leases;

RESET ROLE;
