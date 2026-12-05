SET ROLE planext4u_configuration_owner;

-- Backfill and trigger installation see the same immutable set of receipts.
LOCK TABLE configuration.advertising_cash_receipts IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE configuration.advertising_cash_adjustments (
    LIKE configuration.advertising_cash_receipts INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
    original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_receipts(change_id),
    PRIMARY KEY (change_id)
);
CREATE INDEX advertising_cash_adjustments_original ON configuration.advertising_cash_adjustments
    (original_change_id, recorded_at DESC, change_id DESC);

CREATE TABLE configuration.advertising_cash_change_claims (
    change_id text COLLATE "C" PRIMARY KEY,
    unadjusted_minor bigint CHECK (unadjusted_minor >= 0)
);
COMMENT ON TABLE configuration.advertising_cash_change_claims IS
    'Private change ID fence for both cash event types. Credits hold their remaining adjustment capacity, while adjustments have a NULL capacity.';

CREATE TABLE configuration.advertising_cash_source_claims (
    authority_id text COLLATE "C" NOT NULL,
    reference text COLLATE "C" NOT NULL,
    PRIMARY KEY (authority_id, reference)
);
COMMENT ON TABLE configuration.advertising_cash_source_claims IS
    'Private occupancy of canonical issuer references across credit and adjustment events. Historical references that occupied multiple roles still occupy one key.';

INSERT INTO configuration.advertising_cash_change_claims(change_id,unadjusted_minor)
SELECT change_id,amount_minor FROM configuration.advertising_cash_receipts;

INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
SELECT remittance_authority_id,remittance_reference FROM configuration.advertising_cash_receipts
UNION
SELECT bank_authority_id,bank_movement_reference FROM configuration.advertising_cash_receipts
ON CONFLICT DO NOTHING;

CREATE FUNCTION configuration.validate_advertising_cash_adjustment()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    original configuration.advertising_cash_receipts%ROWTYPE;
BEGIN
    SELECT * INTO original FROM configuration.advertising_cash_receipts WHERE change_id=NEW.original_change_id;
    NEW.recorded_at:=clock_timestamp();
    IF NOT FOUND OR (original.tenant_id,original.country_code,original.provider,original.publisher_id,
        original.settlement_account_id,original.currency,original.remittance_authority_id,original.bank_authority_id)
        IS DISTINCT FROM (NEW.tenant_id,NEW.country_code,NEW.provider,NEW.publisher_id,
        NEW.settlement_account_id,NEW.currency,NEW.remittance_authority_id,NEW.bank_authority_id)
        OR NOT COALESCE(NEW.remittance_finalized_at BETWEEN original.remittance_finalized_at AND NEW.recorded_at
            AND NEW.bank_settled_at BETWEEN original.bank_settled_at AND NEW.recorded_at
            AND NEW.recorded_at >= original.recorded_at,false)
    THEN
        RAISE check_violation USING MESSAGE='advertising cash adjustment does not match the original receipt',
            CONSTRAINT='advertising_cash_adjustment_original';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_cash_adjustment() FROM PUBLIC;

CREATE FUNCTION configuration.claim_advertising_cash_event()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_TABLE_NAME='advertising_cash_receipts' THEN
        INSERT INTO configuration.advertising_cash_change_claims(change_id,unadjusted_minor)
        VALUES (NEW.change_id,NEW.amount_minor);
    ELSE
        INSERT INTO configuration.advertising_cash_change_claims(change_id) VALUES (NEW.change_id);
    END IF;

    INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
    SELECT evidence.authority_id,evidence.reference
    FROM (VALUES (NEW.remittance_authority_id,NEW.remittance_reference),
                 (NEW.bank_authority_id,NEW.bank_movement_reference)) AS evidence(authority_id,reference)
    ORDER BY evidence.authority_id COLLATE "C",evidence.reference COLLATE "C";

    IF TG_TABLE_NAME='advertising_cash_adjustments' THEN
        UPDATE configuration.advertising_cash_change_claims
        SET unadjusted_minor=unadjusted_minor-NEW.amount_minor
        WHERE change_id=NEW.original_change_id AND unadjusted_minor>=NEW.amount_minor;
        IF NOT FOUND THEN
            RAISE check_violation USING MESSAGE='advertising cash adjustments exceed the original credit',
                CONSTRAINT='advertising_cash_adjustment_balance';
        END IF;
    END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.claim_advertising_cash_event() FROM PUBLIC;

CREATE TRIGGER advertising_cash_adjustment_matches_original
BEFORE INSERT ON configuration.advertising_cash_adjustments
FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_cash_adjustment();

-- AFTER INSERT ensures a receipt ignored by its existing ON CONFLICT clause
-- does not claim any keys or modify the original adjustment capacity.
CREATE TRIGGER advertising_cash_receipt_claims
AFTER INSERT ON configuration.advertising_cash_receipts
FOR EACH ROW EXECUTE FUNCTION configuration.claim_advertising_cash_event();
CREATE TRIGGER advertising_cash_adjustment_claims
AFTER INSERT ON configuration.advertising_cash_adjustments
FOR EACH ROW EXECUTE FUNCTION configuration.claim_advertising_cash_event();

CREATE TRIGGER advertising_cash_adjustments_immutable
BEFORE UPDATE OR DELETE ON configuration.advertising_cash_adjustments
FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_cash_adjustments_no_truncate
BEFORE TRUNCATE ON configuration.advertising_cash_adjustments
FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

REVOKE ALL ON configuration.advertising_cash_adjustments,configuration.advertising_cash_change_claims,
    configuration.advertising_cash_source_claims FROM PUBLIC;
GRANT SELECT, INSERT ON configuration.advertising_cash_adjustments TO planext4u_admin_runtime;
CREATE VIEW configuration.advertising_cash_receipt_balances AS
SELECT DISTINCT change_id AS original_change_id,unadjusted_minor AS remaining_minor
FROM configuration.advertising_cash_change_claims WHERE unadjusted_minor IS NOT NULL;
REVOKE ALL ON configuration.advertising_cash_receipt_balances FROM PUBLIC;
GRANT SELECT ON configuration.advertising_cash_receipt_balances TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.advertising_cash_adjustments IS
    'Append-only verified cash debits for an original scoped advertising receipt. Source amounts are positive magnitudes. These rows do not recognize geographic earnings or alter franchise payouts.';

RESET ROLE;
