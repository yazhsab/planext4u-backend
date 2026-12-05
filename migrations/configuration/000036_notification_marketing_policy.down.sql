SET ROLE planext4u_configuration_owner;
DROP FUNCTION configuration.notification_marketing_policy(uuid,text);
REVOKE USAGE ON SCHEMA configuration FROM planext4u_identity_owner;
RESET ROLE;
