SET ROLE planext4u_admin_owner;
LOCK TABLE admin.changes IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM admin.changes c WHERE c.command->>'domain'='POLICY'
        AND c.command->>'action'='ERASE_UNUSED_DELIVERY_SIGNATURE_VERSIONS') THEN
        RAISE EXCEPTION 'cannot discard unused delivery signature erasure approval authority';
    END IF;
END $$;
DROP FUNCTION admin.unused_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid);
DROP INDEX admin.unused_delivery_signature_erasure_approval_events;
RESET ROLE;
