SET ROLE planext4u_supply_owner;
DROP FUNCTION supply.lock_approved_carrier_vendor(uuid,text,uuid);
REVOKE USAGE ON SCHEMA supply FROM planext4u_ordering_owner;
RESET ROLE;
