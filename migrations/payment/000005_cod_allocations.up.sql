SET ROLE planext4u_payment_owner;

ALTER TABLE payment.payments
    ADD COLUMN cod_collected_minor bigint NOT NULL DEFAULT 0 CHECK (cod_collected_minor >= 0),
    ADD COLUMN cod_cancelled_minor bigint NOT NULL DEFAULT 0 CHECK (cod_cancelled_minor >= 0),
    ADD CONSTRAINT payment_cod_allocation_totals_check CHECK (cod_collected_minor + cod_cancelled_minor <= amount_minor);

CREATE TABLE payment.cod_allocations (
    payment_id uuid NOT NULL REFERENCES payment.payments(id),
    allocation_id uuid NOT NULL,
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    customer_identity_id uuid NOT NULL,
    amount_minor bigint NOT NULL CHECK (amount_minor >= 0),
    currency char(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    status text NOT NULL CHECK (status IN ('PENDING','COLLECTED','CANCELLED')),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (payment_id, allocation_id)
);
CREATE INDEX payment_cod_allocation_scope_idx ON payment.cod_allocations(tenant_id,country,customer_identity_id,payment_id);
GRANT SELECT,INSERT,UPDATE ON payment.cod_allocations TO planext4u_payment_runtime;
RESET ROLE;
