SET ROLE planext4u_commerce_owner;
REVOKE SELECT ON commerce.geographic_address_authority FROM planext4u_catalog_runtime;
REVOKE EXECUTE ON FUNCTION commerce.saved_address_erased(uuid,text,uuid) FROM planext4u_catalog_runtime;
REVOKE USAGE ON SCHEMA commerce FROM planext4u_catalog_runtime;
RESET ROLE;
