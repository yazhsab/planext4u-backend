SET ROLE planext4u_commerce_owner;
GRANT USAGE ON SCHEMA commerce TO planext4u_local_verticals_runtime;
GRANT SELECT ON commerce.geographic_address_authority TO planext4u_local_verticals_runtime;
RESET ROLE;
