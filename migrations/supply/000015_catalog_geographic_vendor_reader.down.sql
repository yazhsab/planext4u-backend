SET ROLE planext4u_supply_owner;
REVOKE SELECT ON supply.geographic_vendor_authority FROM planext4u_catalog_runtime;
REVOKE USAGE ON SCHEMA supply FROM planext4u_catalog_runtime;
RESET ROLE;
