SET ROLE planext4u_supply_owner;
DROP TRIGGER geographic_vendor_mutation ON supply.vendor_applications;
DROP FUNCTION supply.lock_geographic_vendor_mutation();
DROP VIEW supply.geographic_vendor_authority;
RESET ROLE;
