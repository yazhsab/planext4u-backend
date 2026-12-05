SET ROLE planext4u_configuration_owner;
DROP FUNCTION configuration.notification_preference_erasure_allowed(uuid,text,bigint,uuid,text);
REVOKE USAGE ON SCHEMA configuration FROM planext4u_notification_owner;
RESET ROLE;
