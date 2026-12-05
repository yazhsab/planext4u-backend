SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.admin_policy_revisions (
 tenant_id text NOT NULL,country text NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 PRIMARY KEY(tenant_id,country),CHECK((tenant_id='GLOBAL' AND country='*') OR (tenant_id<>'GLOBAL' AND country ~ '^[A-Z]{2}$'))
);
CREATE TABLE configuration.admin_permission_cells (
 tenant_id text NOT NULL,country text NOT NULL,role text NOT NULL,section text NOT NULL,action text NOT NULL,
 allowed boolean NOT NULL,revision bigint NOT NULL CHECK(revision>0),change_id text NOT NULL,
 PRIMARY KEY(tenant_id,country,role,section,action),
 CHECK(role IN('SUPER_ADMIN','PLATFORM_ADMIN','TENANT_ADMIN','PROGRAM_ADMIN','CONTENT_ADMIN','PROMOTION_MANAGER','PARTICIPANT_ADMIN','VIEWER')),
 CHECK(section IN('PARTNER_HUB','PROGRAM_SETUP','ADMIN_TOOLKIT','INTEGRATION_HUB','COMMUNICATIONS','SETTINGS','FOUNDATION_TOOLS','EXPERIENCE_STUDIO','MEMBERSHIP_TIERING')),
 CHECK(action IN('READ','CREATE','UPDATE','DELETE','PUBLISH')),
 CHECK(role<>'VIEWER' OR action='READ' OR NOT allowed),
 CHECK(role<>'SUPER_ADMIN' OR allowed),
 FOREIGN KEY(tenant_id,country) REFERENCES configuration.admin_policy_revisions(tenant_id,country)
);
CREATE TABLE configuration.admin_role_bindings (
 tenant_id text NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),subject_id text NOT NULL,
 roles text[] NOT NULL,revision bigint NOT NULL CHECK(revision>0),updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,subject_id)
);
CREATE TABLE configuration.admin_authorization_snapshots (
 change_id text PRIMARY KEY,tenant_id text NOT NULL,country char(2) NOT NULL,subject_id text NOT NULL,
 roles text[] NOT NULL,command jsonb NOT NULL CHECK(jsonb_typeof(command)='object'),created_at timestamptz NOT NULL
);
CREATE TABLE configuration.admin_policy_commands (
 change_id text PRIMARY KEY,tenant_id text NOT NULL,country char(2) NOT NULL,
 requested_by text NOT NULL,approved_by text NOT NULL,fingerprint text NOT NULL,
 action text NOT NULL,target_id text NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL,
 CHECK(requested_by<>approved_by)
);
GRANT USAGE ON SCHEMA configuration TO planext4u_admin_runtime;
GRANT SELECT,INSERT ON configuration.admin_policy_revisions,configuration.admin_permission_cells,configuration.admin_role_bindings,
 configuration.admin_authorization_snapshots,configuration.admin_policy_commands TO planext4u_admin_runtime;
GRANT UPDATE(revision) ON configuration.admin_policy_revisions TO planext4u_admin_runtime;
GRANT UPDATE(allowed,revision,change_id) ON configuration.admin_permission_cells TO planext4u_admin_runtime;
GRANT UPDATE(roles,revision,updated_at) ON configuration.admin_role_bindings TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.admin_role_bindings IS 'Explicit live scoped roles; an empty role array is a revocation tombstone and must not fall back to old session claims.';
COMMENT ON TABLE configuration.admin_authorization_snapshots IS 'Server-trusted requester role snapshots for live pending-operation reauthorization; never accepted from a command payload.';
RESET ROLE;
