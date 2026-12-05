SET ROLE planext4u_ordering_owner;
CREATE TABLE ordering.cancellation_compensations (
 order_id uuid PRIMARY KEY REFERENCES ordering.orders(id),
 tenant_id uuid NOT NULL, country char(2) NOT NULL, customer_identity_id uuid NOT NULL,
 attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
 next_attempt_at timestamptz NOT NULL, lease_token uuid, lease_until timestamptz,
 completed_at timestamptz, created_at timestamptz NOT NULL
);
CREATE INDEX ordering_cancellation_compensation_due_idx ON ordering.cancellation_compensations (next_attempt_at,created_at) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE ON ordering.cancellation_compensations TO planext4u_ordering_runtime;
COMMENT ON TABLE ordering.cancellation_compensations IS 'Durable compensation intent committed with customer cancellation. Completion means payment cancellation/refund confirmed, inventory restored and wallet debit reversed. No provider response or personal data.';
RESET ROLE;
