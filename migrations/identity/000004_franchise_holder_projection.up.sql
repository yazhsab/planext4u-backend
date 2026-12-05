SET ROLE planext4u_identity_owner;
CREATE VIEW identity.franchise_license_holders AS SELECT id,tenant_id FROM identity.identities WHERE disabled_at IS NULL;
GRANT USAGE ON SCHEMA identity TO planext4u_admin_runtime;
GRANT SELECT ON identity.franchise_license_holders TO planext4u_admin_runtime;
RESET ROLE;
