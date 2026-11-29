BEGIN;
SET ROLE planext4u_admin_owner;
REVOKE ALL ON FUNCTION admin.lock_rider_decline_reason(uuid,char,text) FROM planext4u_fulfillment_runtime;
DROP FUNCTION admin.lock_rider_decline_reason(uuid,char,text);
RESET ROLE;
COMMIT;
