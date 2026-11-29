BEGIN;
SET ROLE planext4u_admin_owner;
REVOKE ALL ON FUNCTION admin.rider_decline_reasons_governed(uuid,char) FROM planext4u_configuration_runtime;
DROP FUNCTION admin.rider_decline_reasons_governed(uuid,char);
RESET ROLE;
COMMIT;
