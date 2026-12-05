SET ROLE planext4u_commerce_owner;
REVOKE SELECT ON commerce.geographic_address_authority FROM planext4u_local_verticals_runtime;
REVOKE USAGE ON SCHEMA commerce FROM planext4u_local_verticals_runtime;
RESET ROLE;
