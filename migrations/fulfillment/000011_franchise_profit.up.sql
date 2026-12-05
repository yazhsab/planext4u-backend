SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.franchise_rules (
 tenant_id uuid NOT NULL, country char(2) NOT NULL, version text NOT NULL,
 policy jsonb NOT NULL, published_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,version)
);
CREATE TABLE fulfillment.franchise_centers (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL, country char(2) NOT NULL,
 tier text NOT NULL CHECK(tier IN ('MICRO','MINI','MASTER')), parent_id uuid,
 name text NOT NULL, postal_codes text[] NOT NULL,
 radius_meters bigint NOT NULL CHECK(radius_meters BETWEEN 100 AND 1000000),
 created_at timestamptz NOT NULL, UNIQUE(tenant_id,country,id),
 FOREIGN KEY(tenant_id,country,parent_id) REFERENCES fulfillment.franchise_centers(tenant_id,country,id)
);
CREATE TABLE fulfillment.franchise_licenses (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL, country char(2) NOT NULL,
 center_id uuid NOT NULL, holder_id uuid NOT NULL, valid_from timestamptz NOT NULL,
 valid_until timestamptz, verification_reference text NOT NULL,
 approved_by uuid NOT NULL, created_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,center_id,holder_id),
 FOREIGN KEY(tenant_id,country,center_id) REFERENCES fulfillment.franchise_centers(tenant_id,country,id),
 CHECK(valid_until IS NULL OR valid_until >= valid_from)
);
CREATE TABLE fulfillment.franchise_costs (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 micro_center_id uuid NOT NULL, recognized_at timestamptz NOT NULL,
 currency char(3) NOT NULL, revenue_minor bigint NOT NULL CHECK(revenue_minor >= 0),
 costs jsonb NOT NULL,evidence_reference text NOT NULL,created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,order_id),
 FOREIGN KEY(tenant_id,country,micro_center_id) REFERENCES fulfillment.franchise_centers(tenant_id,country,id)
);
CREATE TABLE fulfillment.franchise_batches (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 starts_at timestamptz NOT NULL,ends_at timestamptz NOT NULL,
 policy_version text NOT NULL,currency char(3) NOT NULL,
 state text NOT NULL CHECK(state IN ('POSTED','REVERSED')),
 snapshot jsonb NOT NULL,created_at timestamptz NOT NULL,reversed_at timestamptz,
 UNIQUE(tenant_id,country,id),CHECK(ends_at > starts_at)
);
CREATE TABLE fulfillment.franchise_source_claims (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 batch_id uuid NOT NULL, PRIMARY KEY(tenant_id,country,order_id),
 FOREIGN KEY(tenant_id,country,batch_id) REFERENCES fulfillment.franchise_batches(tenant_id,country,id)
);
CREATE TABLE fulfillment.franchise_profit_entries (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL,country char(2) NOT NULL,
 batch_id uuid NOT NULL,center_id uuid NOT NULL,holder_id uuid NOT NULL,
 amount_minor bigint NOT NULL,currency char(3) NOT NULL,
 kind text NOT NULL CHECK(kind IN ('ACCRUAL','REVERSAL')),
 reverses_id uuid UNIQUE REFERENCES fulfillment.franchise_profit_entries(id),
 created_at timestamptz NOT NULL,
 UNIQUE(batch_id,center_id,holder_id,kind),
 FOREIGN KEY(tenant_id,country,batch_id) REFERENCES fulfillment.franchise_batches(tenant_id,country,id),
 CHECK((kind='ACCRUAL' AND amount_minor>=0 AND reverses_id IS NULL) OR
       (kind='REVERSAL' AND amount_minor<=0 AND reverses_id IS NOT NULL))
);
CREATE INDEX franchise_profit_holder ON fulfillment.franchise_profit_entries(tenant_id,country,holder_id,created_at DESC,id);
CREATE TABLE fulfillment.franchise_commands (
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 fingerprint char(64) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL,
 action text NOT NULL,target_id text NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL,
 CHECK(requested_by <> approved_by)
);
GRANT SELECT ON fulfillment.franchise_rules,fulfillment.franchise_centers,fulfillment.franchise_licenses,
 fulfillment.franchise_batches,fulfillment.franchise_profit_entries TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON fulfillment.franchise_rules,fulfillment.franchise_centers,fulfillment.franchise_costs,
 fulfillment.franchise_profit_entries,fulfillment.franchise_commands TO planext4u_admin_runtime;
GRANT SELECT,INSERT,UPDATE ON fulfillment.franchise_licenses,fulfillment.franchise_batches TO planext4u_admin_runtime;
GRANT SELECT,INSERT,DELETE ON fulfillment.franchise_source_claims TO planext4u_admin_runtime;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_admin_runtime;
RESET ROLE;
