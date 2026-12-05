SET ROLE planext4u_identity_owner;
CREATE VIEW identity.organization_subjects AS SELECT id,tenant_id,created_at,disabled_at FROM identity.identities;
GRANT SELECT ON identity.organization_subjects TO planext4u_admin_runtime;
RESET ROLE;
