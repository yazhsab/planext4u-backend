SET ROLE planext4u_admin_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM admin.changes WHERE status='EXECUTED' AND command->>'domain'='POLICY' AND command->>'action'='ERASE_BOUND_DELIVERY_PHOTO_VERSIONS') THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery photo approval history prevents rollback';
    END IF;
END $$;
DROP FUNCTION admin.bound_delivery_photo_erasure_approved(uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,uuid,uuid,uuid,uuid,text);
RESET ROLE;
