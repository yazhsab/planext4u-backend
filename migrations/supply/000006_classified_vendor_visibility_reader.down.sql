SET ROLE planext4u_supply_owner;
REVOKE SELECT ON supply.geographic_vendor_authority FROM planext4u_local_verticals_runtime;
REVOKE USAGE ON SCHEMA supply FROM planext4u_local_verticals_runtime;
RESET ROLE;
