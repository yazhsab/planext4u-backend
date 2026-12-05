SET ROLE planext4u_identity_owner;
GRANT USAGE ON SCHEMA identity TO planext4u_bankverification_runtime;
GRANT SELECT ON identity.franchise_license_holders TO planext4u_bankverification_runtime;
RESET ROLE;
