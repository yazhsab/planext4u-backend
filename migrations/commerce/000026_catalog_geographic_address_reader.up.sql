SET ROLE planext4u_commerce_owner;
GRANT USAGE ON SCHEMA commerce TO planext4u_catalog_runtime;
GRANT SELECT ON commerce.geographic_address_authority TO planext4u_catalog_runtime;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erased(uuid,text,uuid) TO planext4u_catalog_runtime;
RESET ROLE;
