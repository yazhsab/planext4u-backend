SET ROLE planext4u_admin_owner;

LOCK TABLE admin.changes IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM admin.changes c WHERE c.command->>'domain'='POLICY'
        AND c.command->>'action'='RECOVER_BOUND_DELIVERY_SIGNATURE_VERSIONS') THEN
        RAISE EXCEPTION 'cannot discard bound delivery signature restore recovery approvals';
    END IF;
END $$;
DROP FUNCTION admin.bound_delivery_signature_restore_recovery_approved(
    uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz);
DROP INDEX admin.bound_signature_restore_recovery_approval_events;

RESET ROLE;
