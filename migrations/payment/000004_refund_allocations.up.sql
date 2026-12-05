SET ROLE planext4u_payment_owner;
CREATE TABLE payment.refund_allocations (
 id uuid PRIMARY KEY,
 payment_id uuid NOT NULL REFERENCES payment.payments(id),
 tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_identity_id uuid NOT NULL,
 allocation_id text NOT NULL,amount_minor bigint NOT NULL CHECK(amount_minor>0),currency char(3) NOT NULL,
 request_fingerprint char(64) NOT NULL CHECK(request_fingerprint ~ '^[a-f0-9]{64}$'),
 status text NOT NULL CHECK(status IN ('REFUND_REQUESTED','REFUND_SUBMITTED','REFUND_FAILED','REFUNDED')),
 provider_refund_reference text,
 created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(payment_id,allocation_id)
);
CREATE UNIQUE INDEX payment_refund_allocation_provider_idx ON payment.refund_allocations(provider_refund_reference) WHERE provider_refund_reference IS NOT NULL;
CREATE INDEX payment_refund_allocation_pending_idx ON payment.refund_allocations(payment_id,status);
GRANT SELECT,INSERT,UPDATE ON payment.refund_allocations TO planext4u_payment_runtime;
RESET ROLE;
