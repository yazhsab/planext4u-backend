SET ROLE planext4u_admin_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM admin.changes WHERE status='EXECUTED'
        AND command->>'domain'='POLICY' AND command->>'action'='RESERVE_UNUSED_DELIVERY_PHOTO_TOMBSTONE') THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo approval history prevents reversal';
    END IF;
END $$;
DROP FUNCTION admin.unused_delivery_photo_tombstone_approved(uuid,text,uuid,text,bigint,uuid,uuid,uuid,uuid,uuid,uuid,bigint);
RESET ROLE;
