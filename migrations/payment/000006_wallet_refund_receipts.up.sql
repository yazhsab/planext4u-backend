SET ROLE planext4u_payment_owner;
CREATE TABLE payment.wallet_refund_receipts (
    payment_id uuid PRIMARY KEY REFERENCES payment.payments(id),
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    customer_identity_id uuid NOT NULL,
    debit_entry_id uuid NOT NULL UNIQUE,
    source_reference text NOT NULL,
    points bigint NOT NULL CHECK(points>0),
    amount_minor bigint NOT NULL CHECK(amount_minor>0),
    currency char(3) NOT NULL,
    receipt_digest char(64) NOT NULL,
    reversal_entry_ids uuid[] NOT NULL CHECK(cardinality(reversal_entry_ids)>0),
    created_at timestamptz NOT NULL
);
COMMENT ON TABLE payment.wallet_refund_receipts IS 'Immutable full-wallet refund attestation from the scoped original debit and actual complete reversal ledger. No provider payout or historical backfill.';
GRANT SELECT,INSERT ON payment.wallet_refund_receipts TO planext4u_payment_runtime;
RESET ROLE;
