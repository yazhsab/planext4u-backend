SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.notification_preference_erasure_approved(uuid,text,text,bigint,uuid);
DROP INDEX admin.notification_preference_erasure_approval_events;
REVOKE USAGE ON SCHEMA admin FROM planext4u_notification_owner;
RESET ROLE;
