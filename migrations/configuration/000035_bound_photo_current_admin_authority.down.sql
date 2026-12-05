SET ROLE planext4u_configuration_owner;
DROP FUNCTION configuration.bound_photo_erasure_admins_current(uuid,text,text,text);
REVOKE USAGE ON SCHEMA configuration FROM planext4u_admin_owner;
RESET ROLE;
