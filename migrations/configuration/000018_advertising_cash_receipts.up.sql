SET ROLE planext4u_configuration_owner;

CREATE TABLE configuration.advertising_cash_receipts (
    change_id text COLLATE "C" PRIMARY KEY CHECK (change_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    tenant_id uuid NOT NULL,
    country_code text COLLATE "C" NOT NULL CHECK (country_code ~ '^[A-Z]{2}$'),
    provider text COLLATE "C" NOT NULL CHECK (provider ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    publisher_id text COLLATE "C" NOT NULL CHECK (publisher_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    settlement_account_id text COLLATE "C" NOT NULL CHECK (settlement_account_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    requested_by uuid NOT NULL,
    approved_by uuid NOT NULL CHECK (approved_by <> requested_by),
    request_sha256 text COLLATE "C" NOT NULL CHECK (request_sha256 ~ '^[a-f0-9]{64}$'),
    remittance_authority_id text COLLATE "C" NOT NULL CHECK (remittance_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    remittance_reference text COLLATE "C" NOT NULL CHECK (remittance_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    remittance_evidence_sha256 text COLLATE "C" NOT NULL CHECK (remittance_evidence_sha256 ~ '^[a-f0-9]{64}$'),
    remittance_finalized_at timestamptz NOT NULL CHECK (isfinite(remittance_finalized_at)),
    bank_authority_id text COLLATE "C" NOT NULL CHECK (bank_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    bank_movement_reference text COLLATE "C" NOT NULL CHECK (bank_movement_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    bank_evidence_sha256 text COLLATE "C" NOT NULL CHECK (bank_evidence_sha256 ~ '^[a-f0-9]{64}$'),
    bank_settled_at timestamptz NOT NULL CHECK (isfinite(bank_settled_at)),
    currency text COLLATE "C" NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(recorded_at)),
    CHECK (remittance_authority_id <> bank_authority_id),
    UNIQUE (remittance_authority_id, remittance_reference),
    UNIQUE (bank_authority_id, bank_movement_reference)
);

CREATE INDEX advertising_cash_receipts_scope ON configuration.advertising_cash_receipts
    (tenant_id, country_code, recorded_at DESC, change_id DESC);

CREATE TRIGGER advertising_cash_receipts_immutable
BEFORE UPDATE OR DELETE ON configuration.advertising_cash_receipts
FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();

CREATE TRIGGER advertising_cash_receipts_no_truncate
BEFORE TRUNCATE ON configuration.advertising_cash_receipts
FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

REVOKE ALL ON configuration.advertising_cash_receipts FROM PUBLIC;
GRANT SELECT, INSERT ON configuration.advertising_cash_receipts TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.advertising_cash_receipts IS
    'Append-only receipts for exact matches of independently authenticated final advertising remittances and settled bank credits. Receipts capture cash evidence without assigning revenue, taxes, rewards or payouts.';

RESET ROLE;
