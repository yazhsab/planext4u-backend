SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.scoped_vendor_bank_replacement_approved(uuid,text,uuid,text,uuid,uuid,bigint,uuid);
DROP INDEX admin.vendor_bank_replacement_approval_events;
REVOKE USAGE ON SCHEMA admin FROM planext4u_supply_owner;
RESET ROLE;
