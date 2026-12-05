SET ROLE planext4u_payment_owner;
CREATE TABLE payment.outcome_deliveries (
    payment_id uuid PRIMARY KEY REFERENCES payment.payments(id),
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    customer_identity_id uuid NOT NULL,
    generation bigint NOT NULL CHECK(generation>0),
    acknowledged_generation bigint NOT NULL DEFAULT 0 CHECK(acknowledged_generation>=0 AND acknowledged_generation<=generation),
    next_attempt_at timestamptz,
    lease_token uuid,
    lease_until timestamptz,
    lease_generation bigint,
    attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    CHECK((lease_token IS NULL)=(lease_until IS NULL)),
    CHECK((lease_token IS NULL)=(lease_generation IS NULL)),
    CHECK(lease_generation IS NULL OR lease_generation>acknowledged_generation AND lease_generation<=generation),
    CHECK((acknowledged_generation<generation)=(next_attempt_at IS NOT NULL))
);
CREATE INDEX payment_outcomes_due ON payment.outcome_deliveries(next_attempt_at,payment_id) WHERE acknowledged_generation<generation;
COMMENT ON TABLE payment.outcome_deliveries IS 'New verified ledger outcomes only; scoped durable at-least-once delivery to source orchestration. Generation acknowledgement cannot consume a newer racing event. No historical money inference or backfill.';
GRANT SELECT,INSERT,UPDATE ON payment.outcome_deliveries TO planext4u_payment_runtime;
RESET ROLE;
