SET ROLE planext4u_admin_owner;
LOCK TABLE admin.changes IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM admin.changes c WHERE c.command->>'domain'='POLICY'
        AND c.command->>'action'='ERASE_BOUND_DELIVERY_SIGNATURE_VERSIONS') THEN
        RAISE EXCEPTION 'cannot discard bound delivery signature erasure approval authority';
    END IF;
END $$;
DROP FUNCTION admin.bound_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid,uuid,text);
DROP INDEX admin.bound_delivery_signature_erasure_approval_events;
RESET ROLE;
