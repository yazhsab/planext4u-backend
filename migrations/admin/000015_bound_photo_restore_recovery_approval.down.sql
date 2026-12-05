SET ROLE planext4u_admin_owner;
LOCK TABLE admin.changes IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS(SELECT FROM admin.changes WHERE command->>'domain'='POLICY' AND command->>'action'='RECOVER_BOUND_DELIVERY_PHOTO_VERSIONS') THEN
        RAISE EXCEPTION 'cannot discard bound delivery photo restore recovery approvals';
    END IF;
END $$;
DROP FUNCTION admin.bound_delivery_photo_restore_recovery_approved(
    uuid,text,uuid,text,bigint,uuid,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz);
DROP INDEX admin.bound_photo_restore_recovery_approval_events;
RESET ROLE;
