SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.qcommerce_dispatch_policy_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
 policy_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,payload jsonb NOT NULL,created_at timestamptz NOT NULL
);
CREATE TABLE configuration.qcommerce_dispatch_policies(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),currency char(3) NOT NULL CHECK(currency ~ '^[A-Z]{3}$'),
 revision bigint NOT NULL CHECK(revision>0),enabled boolean NOT NULL,snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),
 UNIQUE(tenant_id,country,currency)
);
CREATE TABLE configuration.qcommerce_dispatch_policy_versions(
 policy_id uuid NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL,currency char(3) NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),change_id text NOT NULL REFERENCES configuration.qcommerce_dispatch_policy_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),created_at timestamptz NOT NULL,
 PRIMARY KEY(policy_id,revision),FOREIGN KEY(policy_id) REFERENCES configuration.qcommerce_dispatch_policies(id)
);
GRANT USAGE ON SCHEMA configuration TO planext4u_fulfillment_runtime;
GRANT SELECT ON configuration.qcommerce_dispatch_policies,configuration.qcommerce_dispatch_policy_versions TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON configuration.qcommerce_dispatch_policy_commands,configuration.qcommerce_dispatch_policies,configuration.qcommerce_dispatch_policy_versions TO planext4u_admin_runtime;
GRANT UPDATE(revision,enabled,snapshot) ON configuration.qcommerce_dispatch_policies TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.qcommerce_dispatch_policies IS 'Explicit independently approved gross rider earning tariff. No enabled policy or rate is seeded by migration.';
RESET ROLE;
