SET ROLE planext4u_ordering_owner;
CREATE TABLE ordering.rejection_compensations (
 order_id uuid PRIMARY KEY REFERENCES ordering.orders(id),
 tenant_id uuid NOT NULL, country char(2) NOT NULL, customer_identity_id uuid NOT NULL,
 attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
 next_attempt_at timestamptz NOT NULL, lease_token uuid, lease_until timestamptz,
 completed_at timestamptz, created_at timestamptz NOT NULL
);
CREATE INDEX ordering_rejection_compensation_due_idx ON ordering.rejection_compensations (next_attempt_at,created_at) WHERE completed_at IS NULL;
CREATE INDEX ordering_vendor_snapshot_idx ON ordering.orders USING gin (checkout_snapshot jsonb_path_ops);
GRANT SELECT,INSERT,UPDATE ON ordering.rejection_compensations TO planext4u_ordering_runtime;
COMMENT ON TABLE ordering.rejection_compensations IS 'Durable compensation intent committed with vendor rejection. Completion means payment cancellation/refund confirmed, inventory restored and wallet debit reversed. No provider response or personal data.';
RESET ROLE;
