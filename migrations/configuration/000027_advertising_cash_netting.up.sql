SET ROLE planext4u_configuration_owner;
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_adjustments IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE configuration.advertising_cash_receipts ADD COLUMN netting_evidence_sha256 text COLLATE "C"
    CHECK(netting_evidence_sha256 IS NULL OR netting_evidence_sha256 ~ '^[a-f0-9]{64}$');

CREATE TABLE configuration.advertising_cash_nettings (
    change_id text COLLATE "C" PRIMARY KEY REFERENCES configuration.advertising_cash_receipts(change_id),
    evidence_sha256 text COLLATE "C" NOT NULL CHECK(evidence_sha256 ~ '^[a-f0-9]{64}$'),
    claims jsonb NOT NULL CHECK(jsonb_typeof(claims)='object' AND octet_length(claims::text)<=65536),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(recorded_at))
);
CREATE TABLE configuration.advertising_cash_netting_deductions (
    netting_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_nettings(change_id),
    original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_receipts(change_id),
    reference text COLLATE "C" NOT NULL CHECK(reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),
    finalized_at timestamptz NOT NULL CHECK(isfinite(finalized_at)),
    PRIMARY KEY(netting_change_id,reference)
);
CREATE INDEX advertising_cash_netting_deductions_original ON configuration.advertising_cash_netting_deductions(original_change_id,netting_change_id);

-- Lock before claiming a credit's IDs. Both legacy credits and netting use the
-- same lock order as debit, geography and franchise payout reservations.
CREATE FUNCTION configuration.lock_advertising_cash_credit_scope()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.lock_advertising_cash_credit_scope() FROM PUBLIC;
CREATE TRIGGER advertising_cash_credit_scope BEFORE INSERT ON configuration.advertising_cash_receipts
    FOR EACH ROW EXECUTE FUNCTION configuration.lock_advertising_cash_credit_scope();

CREATE FUNCTION configuration.validate_advertising_cash_netting()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    credit configuration.advertising_cash_receipts%ROWTYPE;
    original configuration.advertising_cash_receipts%ROWTYPE;
    deduction jsonb;
    gross numeric;
    remaining numeric;
    capacity bigint;
    effective timestamptz;
    deduction_effective timestamptz;
BEGIN
    SELECT * INTO credit FROM configuration.advertising_cash_receipts WHERE change_id=NEW.change_id;
    IF NOT FOUND THEN RAISE check_violation USING MESSAGE='netting requires the exact incoming bank credit'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||credit.tenant_id::text||':'||credit.country_code,0));
    NEW.recorded_at:=clock_timestamp();
    IF credit.country_code<>'IN' OR credit.currency<>'INR'
        OR credit.netting_evidence_sha256 IS DISTINCT FROM NEW.evidence_sha256
        OR credit.remittance_evidence_sha256<>NEW.evidence_sha256
        OR (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>8
        OR NEW.claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',credit.tenant_id::text,'country_code',credit.country_code,
            'provider',credit.provider,'publisher_id',credit.publisher_id,'settlement_account_id',credit.settlement_account_id)
        OR NEW.claims->>'authority_id' IS DISTINCT FROM credit.remittance_authority_id
        OR NEW.claims->>'reference' IS DISTINCT FROM credit.remittance_reference
        OR NEW.claims->>'currency' IS DISTINCT FROM credit.currency
        OR NEW.claims->'amount_minor' IS DISTINCT FROM to_jsonb(credit.amount_minor)
        OR jsonb_typeof(NEW.claims->'gross_amount_minor') IS DISTINCT FROM 'number'
        OR COALESCE(NEW.claims->>'gross_amount_minor','') !~ '^[1-9][0-9]*$'
        OR NOT COALESCE(pg_input_is_valid(NEW.claims->>'finalized_at','timestamptz'),false)
        OR jsonb_typeof(NEW.claims->'deductions') IS DISTINCT FROM 'array'
    THEN RAISE check_violation USING MESSAGE='netting evidence does not match the incoming cash receipt'; END IF;
    gross:=(NEW.claims->>'gross_amount_minor')::numeric;
    -- pgx truncates fractional nanoseconds when encoding PostgreSQL timestamps;
    -- PostgreSQL's text parser rounds them. Match the wire encoding while
    -- preserving the complete signed JSON and its original fingerprint.
    effective:=regexp_replace(NEW.claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
    IF gross NOT BETWEEN credit.amount_minor+1::numeric AND 9007199254740991
        OR effective IS DISTINCT FROM credit.remittance_finalized_at
        OR NOT isfinite(effective) OR effective>NEW.recorded_at
        OR jsonb_array_length(NEW.claims->'deductions') NOT BETWEEN 1 AND 50
    THEN RAISE check_violation USING MESSAGE='invalid final netting amount or chronology'; END IF;
    SELECT unadjusted_minor INTO capacity FROM configuration.advertising_cash_change_claims WHERE change_id=NEW.change_id FOR UPDATE;
    IF capacity IS DISTINCT FROM credit.amount_minor THEN
        RAISE check_violation USING MESSAGE='netting must accompany the original unadjusted cash credit';
    END IF;
    remaining:=gross-credit.amount_minor;
    FOR deduction IN SELECT value FROM jsonb_array_elements(NEW.claims->'deductions') ORDER BY value->>'reference' COLLATE "C" LOOP
        IF jsonb_typeof(deduction) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(deduction))<>4
            OR jsonb_typeof(deduction->'original_remittance_reference') IS DISTINCT FROM 'string'
            OR jsonb_typeof(deduction->'reference') IS DISTINCT FROM 'string'
            OR COALESCE(deduction->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            OR jsonb_typeof(deduction->'amount_minor') IS DISTINCT FROM 'number'
            OR COALESCE(deduction->>'amount_minor','') !~ '^[1-9][0-9]*$'
            OR (deduction->>'amount_minor')::numeric>remaining
            OR NOT COALESCE(pg_input_is_valid(deduction->>'finalized_at','timestamptz'),false)
        THEN RAISE check_violation USING MESSAGE='invalid exact publisher recovery'; END IF;
        deduction_effective:=regexp_replace(deduction->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
        SELECT * INTO original FROM configuration.advertising_cash_receipts r
            WHERE r.remittance_authority_id=credit.remittance_authority_id
              AND r.remittance_reference=deduction->>'original_remittance_reference';
        IF NOT FOUND OR original.change_id=credit.change_id
            OR (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.bank_authority_id)
                IS DISTINCT FROM (credit.tenant_id,credit.country_code,credit.provider,credit.publisher_id,credit.settlement_account_id,credit.currency,credit.bank_authority_id)
            OR NOT COALESCE(deduction_effective BETWEEN original.remittance_finalized_at AND effective,false)
            OR NOT isfinite(deduction_effective)
            OR original.bank_settled_at>credit.bank_settled_at OR original.recorded_at>credit.recorded_at
        THEN RAISE check_violation USING MESSAGE='netting recovery must match the original scoped cash receipt'; END IF;
        -- One issuer reference cannot be both a separately settled debit and a
        -- deduction, nor be consumed again by another future deposit.
        INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
            VALUES(credit.remittance_authority_id,deduction->>'reference');
        UPDATE configuration.advertising_cash_change_claims
            SET unadjusted_minor=unadjusted_minor-(deduction->>'amount_minor')::bigint
            WHERE change_id=original.change_id AND unadjusted_minor>=(deduction->>'amount_minor')::bigint;
        IF NOT FOUND THEN RAISE check_violation USING MESSAGE='netting recoveries exceed original unadjusted earnings'; END IF;
        remaining:=remaining-(deduction->>'amount_minor')::numeric;
    END LOOP;
    IF remaining<>0 THEN RAISE check_violation USING MESSAGE='netting recoveries must conserve the exact incoming cash'; END IF;
    UPDATE configuration.advertising_cash_change_claims SET unadjusted_minor=gross::bigint WHERE change_id=NEW.change_id;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_cash_netting() FROM PUBLIC;

CREATE FUNCTION configuration.publish_advertising_cash_netting()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    INSERT INTO configuration.advertising_cash_netting_deductions(netting_change_id,original_change_id,reference,amount_minor,finalized_at)
    SELECT NEW.change_id,r.change_id,d->>'reference',(d->>'amount_minor')::bigint,
        regexp_replace(d->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
    FROM configuration.advertising_cash_receipts incoming CROSS JOIN LATERAL jsonb_array_elements(NEW.claims->'deductions') d
    JOIN configuration.advertising_cash_receipts r ON r.remittance_authority_id=incoming.remittance_authority_id
        AND r.remittance_reference=d->>'original_remittance_reference'
    WHERE incoming.change_id=NEW.change_id;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.publish_advertising_cash_netting() FROM PUBLIC;

CREATE FUNCTION configuration.require_advertising_cash_netting_evidence()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NEW.netting_evidence_sha256 IS NOT NULL AND NOT EXISTS(
        SELECT FROM configuration.advertising_cash_nettings n WHERE n.change_id=NEW.change_id AND n.evidence_sha256=NEW.netting_evidence_sha256)
    THEN RAISE check_violation USING MESSAGE='netted credit requires atomic final netting evidence'; END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.require_advertising_cash_netting_evidence() FROM PUBLIC;

CREATE TRIGGER advertising_cash_netting_validate BEFORE INSERT ON configuration.advertising_cash_nettings
    FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_cash_netting();
CREATE TRIGGER advertising_cash_netting_publish AFTER INSERT ON configuration.advertising_cash_nettings
    FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_cash_netting();
CREATE CONSTRAINT TRIGGER advertising_cash_netting_atomic AFTER INSERT ON configuration.advertising_cash_receipts
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION configuration.require_advertising_cash_netting_evidence();
CREATE TRIGGER advertising_cash_nettings_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_cash_nettings
    FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_cash_nettings_no_truncate BEFORE TRUNCATE ON configuration.advertising_cash_nettings
    FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_cash_netting_deductions_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_cash_netting_deductions
    FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_cash_netting_deductions_no_truncate BEFORE TRUNCATE ON configuration.advertising_cash_netting_deductions
    FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

CREATE VIEW configuration.advertising_cash_accounting_balances AS
SELECT r.change_id AS original_change_id,r.amount_minor AS cash_amount_minor,
    r.amount_minor+COALESCE((SELECT sum(d.amount_minor) FROM configuration.advertising_cash_netting_deductions d
        WHERE d.netting_change_id=r.change_id),0)::bigint AS gross_amount_minor,b.remaining_minor
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id;

-- The existing geographic protocol accounts for separately settled debits.
-- Keep affected sources ineligible until a protocol explicitly binds every
-- netting fact, even if several later corrections restore the same net amount.
CREATE OR REPLACE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.amount_minor AS original_minor,
    b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,
    a.claims,a.evidence_sha256,a.recorded_at,
    COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false)
        AND r.netting_evidence_sha256 IS NULL
        AND NOT EXISTS(SELECT FROM configuration.advertising_cash_netting_deductions d WHERE d.original_change_id=r.change_id) AS cash_current
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id;

REVOKE ALL ON configuration.advertising_cash_nettings,configuration.advertising_cash_netting_deductions,
    configuration.advertising_cash_accounting_balances FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_cash_nettings TO planext4u_admin_runtime;
GRANT SELECT ON configuration.advertising_cash_netting_deductions,configuration.advertising_cash_accounting_balances TO planext4u_admin_runtime;
RESET ROLE;
