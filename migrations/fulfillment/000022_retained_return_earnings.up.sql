SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.franchise_retained_cost_authorities (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),expected_cost_revision bigint NOT NULL CHECK(expected_cost_revision>0),micro_center_id uuid NOT NULL,
 return_fingerprint char(64) NOT NULL CHECK(return_fingerprint ~ '^[a-f0-9]{64}$'),
 original_authority jsonb NOT NULL,costs jsonb NOT NULL,evidence_reference text NOT NULL,
 requested_by uuid NOT NULL,approved_by uuid NOT NULL,change_id text UNIQUE NOT NULL,
 created_at timestamptz NOT NULL,CHECK(requested_by<>approved_by),
 UNIQUE(tenant_id,country,order_id,revision),
 FOREIGN KEY(change_id) REFERENCES fulfillment.franchise_commands(change_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE fulfillment.franchise_retained_cost_heads (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),authority_id uuid NOT NULL REFERENCES fulfillment.franchise_retained_cost_authorities(id),
 active boolean NOT NULL,updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,order_id)
);
CREATE TABLE fulfillment.franchise_retained_jobs (
 authority_id uuid PRIMARY KEY REFERENCES fulfillment.franchise_retained_cost_authorities(id),
 tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 state text NOT NULL CHECK(state IN ('PENDING','APPLIED','SUPERSEDED','REQUIRES_REVIEW')),
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),next_attempt_at timestamptz NOT NULL,
 lease_token uuid,lease_until timestamptz,last_error text,
 previous_batch_id uuid,replacement_batch_id uuid,
 applied_cost_revision bigint,applied_at timestamptz,created_at timestamptz NOT NULL,
 CHECK((state='APPLIED')=(applied_at IS NOT NULL))
);
CREATE INDEX franchise_retained_jobs_due ON fulfillment.franchise_retained_jobs(next_attempt_at,authority_id) WHERE state='PENDING';
CREATE TABLE fulfillment.franchise_retained_replacements (
 previous_batch_id uuid PRIMARY KEY REFERENCES fulfillment.franchise_batches(id),
 replacement_batch_id uuid NOT NULL UNIQUE REFERENCES fulfillment.franchise_batches(id),
 authority_id uuid NOT NULL REFERENCES fulfillment.franchise_retained_cost_authorities(id),
 tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 return_fingerprint char(64) NOT NULL,created_at timestamptz NOT NULL
);
GRANT SELECT,INSERT ON fulfillment.franchise_retained_cost_authorities,fulfillment.franchise_retained_replacements TO planext4u_admin_runtime;
GRANT SELECT,INSERT,UPDATE ON fulfillment.franchise_retained_cost_heads,fulfillment.franchise_retained_jobs TO planext4u_admin_runtime;
COMMENT ON TABLE fulfillment.franchise_retained_cost_authorities IS 'Independent approval of five absolute retained costs for one exact verified cumulative catalog return fingerprint. No proportional cost or margin inference.';
COMMENT ON TABLE fulfillment.franchise_retained_replacements IS 'Immutable reverse/replace lineage. Actual verified transfers and unknown reservations are preserved; paid cash is never rewritten.';
RESET ROLE;
