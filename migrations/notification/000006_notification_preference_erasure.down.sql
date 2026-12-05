SET ROLE planext4u_notification_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM notification.preference_erasure_receipts) THEN
        RAISE EXCEPTION 'cannot roll back committed preference erasure receipts';
    END IF;
END $$;
DROP FUNCTION notification.execute_preference_erasure(uuid,text,text,bigint,uuid,text);
DROP FUNCTION notification.preference_erasure_ready();
DROP FUNCTION notification.reapply_restored_preference_erasure(uuid,text,text);
DROP TRIGGER protect_erased_preference ON notification.preferences;
DROP FUNCTION notification.prevent_erased_preference_write();
DROP FUNCTION notification.preference_erased(uuid,text);
DROP TABLE notification.preference_erasure_receipts;
DROP FUNCTION notification.protect_preference_erasure_receipt();
REVOKE USAGE ON SCHEMA notification FROM planext4u_admin_runtime;
RESET ROLE;
