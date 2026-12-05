SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.qcommerce_seed_authorizations(
 id uuid PRIMARY KEY,job_id uuid NOT NULL UNIQUE,task_id uuid NOT NULL UNIQUE,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 customer_id uuid NOT NULL,order_id uuid NOT NULL,shipment_id uuid,policy_id uuid NOT NULL,policy_revision bigint NOT NULL CHECK(policy_revision>0),
 earning_minor bigint NOT NULL CHECK(earning_minor BETWEEN 1 AND 9007199254740991),currency char(3) NOT NULL,
 policy_snapshot jsonb NOT NULL,seed_payload jsonb NOT NULL,source_authority jsonb NOT NULL,
 code_digest bytea NOT NULL CHECK(octet_length(code_digest)=32),code_ciphertext bytea NOT NULL,key_id text NOT NULL,
 otp_created_at timestamptz NOT NULL,otp_expires_at timestamptz NOT NULL,created_at timestamptz NOT NULL,task_created_at timestamptz,
 CHECK(otp_created_at>=created_at AND otp_expires_at>otp_created_at)
);
CREATE TABLE fulfillment.qcommerce_task_otps(
 task_id uuid PRIMARY KEY REFERENCES fulfillment.delivery_tasks(id),authorization_id uuid NOT NULL UNIQUE REFERENCES fulfillment.qcommerce_seed_authorizations(id),
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_id uuid NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 code_digest bytea NOT NULL CHECK(octet_length(code_digest)=32),code_ciphertext bytea NOT NULL,key_id text NOT NULL,
 expires_at timestamptz NOT NULL,failed_attempts integer NOT NULL DEFAULT 0 CHECK(failed_attempts BETWEEN 0 AND 5),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL
);
CREATE TABLE fulfillment.qcommerce_customer_otp_outbox(
 id uuid PRIMARY KEY,task_id uuid NOT NULL REFERENCES fulfillment.qcommerce_task_otps(task_id),otp_revision bigint NOT NULL,
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_id uuid NOT NULL,created_at timestamptz NOT NULL,
 next_attempt_at timestamptz NOT NULL,lease_token uuid,lease_until timestamptz,attempts integer NOT NULL DEFAULT 0,
 completed_at timestamptz,outcome text CHECK(outcome IN('ACCEPTED','WITHDRAWN','EXPIRED')),
 UNIQUE(task_id,otp_revision),CHECK((lease_token IS NULL)=(lease_until IS NULL)),CHECK((completed_at IS NULL)=(outcome IS NULL))
);
CREATE INDEX qcommerce_customer_otp_due ON fulfillment.qcommerce_customer_otp_outbox(next_attempt_at,id) WHERE completed_at IS NULL;
CREATE TABLE fulfillment.qcommerce_otp_reissues(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_id uuid NOT NULL,task_id uuid NOT NULL REFERENCES fulfillment.qcommerce_task_otps(task_id),
 idempotency_key text NOT NULL,expected_revision bigint NOT NULL,otp_revision bigint NOT NULL,expires_at timestamptz NOT NULL,created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,customer_id,task_id,idempotency_key)
);
CREATE VIEW fulfillment.settlement_task_origins AS SELECT a.tenant_id,a.country,t.id AS task_id,t.order_id,a.earning_minor,a.currency,a.source_authority AS authority
 FROM fulfillment.qcommerce_seed_authorizations a JOIN fulfillment.delivery_tasks t ON t.id=a.task_id AND t.tenant_id=a.tenant_id AND t.country=a.country AND t.order_id=a.order_id
 AND t.shipment_id IS NOT DISTINCT FROM a.shipment_id AND t.earning_minor=a.earning_minor AND t.currency=a.currency
 JOIN fulfillment.qcommerce_task_routes r ON r.task_id=t.id AND r.tenant_id=t.tenant_id AND r.country=t.country
 JOIN fulfillment.qcommerce_task_otps o ON o.task_id=t.id AND o.authorization_id=a.id
 WHERE a.task_created_at IS NOT NULL AND r.source_fingerprint=a.source_authority->>'route_fingerprint';
CREATE VIEW fulfillment.settlement_delivered_rider_sources AS SELECT id,tenant_id,country,assigned_rider_identity_id,earning_minor,currency,accepted_at,delivered_at,order_id FROM fulfillment.delivery_tasks WHERE status='DELIVERED';
GRANT SELECT,INSERT ON fulfillment.qcommerce_seed_authorizations,fulfillment.qcommerce_task_otps,fulfillment.qcommerce_customer_otp_outbox TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON fulfillment.qcommerce_otp_reissues TO planext4u_fulfillment_runtime;
GRANT UPDATE(task_created_at) ON fulfillment.qcommerce_seed_authorizations TO planext4u_fulfillment_runtime;
GRANT UPDATE(code_digest,code_ciphertext,key_id,otp_created_at,otp_expires_at) ON fulfillment.qcommerce_seed_authorizations TO planext4u_fulfillment_runtime;
GRANT UPDATE(revision,code_digest,code_ciphertext,key_id,expires_at,failed_attempts,updated_at) ON fulfillment.qcommerce_task_otps TO planext4u_fulfillment_runtime;
GRANT UPDATE(next_attempt_at,lease_token,lease_until,attempts,completed_at,outcome) ON fulfillment.qcommerce_customer_otp_outbox TO planext4u_fulfillment_runtime;
GRANT SELECT ON fulfillment.settlement_task_origins TO planext4u_admin_runtime,planext4u_fulfillment_runtime;
GRANT SELECT ON fulfillment.settlement_delivered_rider_sources TO planext4u_admin_runtime,planext4u_fulfillment_runtime;
GRANT SELECT ON fulfillment.qcommerce_seed_authorizations,fulfillment.qcommerce_customer_otp_outbox TO planext4u_admin_runtime;
COMMENT ON TABLE fulfillment.qcommerce_task_otps IS 'AEAD-encrypted task OTP, customer-only read/reissue authority. No plaintext OTP is stored; delivery callbacks and telemetry must never include it.';
RESET ROLE;
