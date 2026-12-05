SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_zero_cash_settlements,configuration.advertising_zero_cash_recoveries IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
 IF EXISTS(SELECT FROM configuration.advertising_zero_cash_settlements) OR EXISTS(SELECT FROM configuration.advertising_zero_cash_recoveries) THEN
  RAISE check_violation USING MESSAGE='non-cash accounting history requires roll-forward repair';
 END IF;
END $$;
CREATE OR REPLACE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.amount_minor AS original_minor,
    b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,
    a.claims,a.evidence_sha256,a.recorded_at,
    COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false)
        AND a.claims->'netting' IS NOT DISTINCT FROM configuration.advertising_cash_netting_facts(r.tenant_id,r.country_code,r.change_id) AS cash_current
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id;

CREATE OR REPLACE VIEW configuration.advertising_geographic_revenue_sources AS
SELECT 'ADVERTISING'::text AS source_kind,s.source_id AS id,s.tenant_id,s.country_code AS country,
    NULL::uuid AS customer_identity_id,s.registered_at AS completed_at,''::text AS postal_code,s.currency,
    s.remaining_minor AS revenue_minor,false AS eligible,jsonb_build_object('recognition_version','advertising-geography-v1',
    'original_change_id',s.original_change_id,'allocation_change_id',NULL) AS authority
FROM configuration.advertising_geographic_status s WHERE s.change_id IS NULL
UNION ALL
SELECT 'ADVERTISING',i.source_id,s.tenant_id,s.country_code,NULL::uuid,s.registered_at,i.postal_code,s.currency,
    (l->>'amount_minor')::bigint,s.cash_current,jsonb_build_object('recognition_version','advertising-geography-v1',
    'original_change_id',s.original_change_id,'allocation_change_id',s.change_id,'allocation_revision',s.revision,
    'evidence_sha256',s.evidence_sha256,'postal_code',i.postal_code,'net_amount_minor',s.remaining_minor,'amount_minor',(l->>'amount_minor')::bigint)
FROM configuration.advertising_geographic_status s
CROSS JOIN LATERAL jsonb_array_elements(s.claims->'lines') l
JOIN configuration.advertising_geographic_line_identities i ON i.original_change_id=s.original_change_id AND i.postal_code=l->>'postal_code';
CREATE OR REPLACE VIEW configuration.advertising_cash_accounting_balances AS
SELECT r.change_id AS original_change_id,r.amount_minor AS cash_amount_minor,
    r.amount_minor+COALESCE((SELECT sum(d.amount_minor) FROM configuration.advertising_cash_netting_deductions d
        WHERE d.netting_change_id=r.change_id),0)::bigint AS gross_amount_minor,b.remaining_minor
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id;
CREATE OR REPLACE FUNCTION configuration.validate_advertising_cash_netting()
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
CREATE OR REPLACE FUNCTION configuration.publish_advertising_cash_netting()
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

DROP TABLE configuration.advertising_zero_cash_recoveries;
DROP VIEW configuration.advertising_accounting_receipts;
DROP TABLE configuration.advertising_zero_cash_settlements;
DROP FUNCTION configuration.validate_advertising_zero_cash_settlement();
DROP FUNCTION configuration.publish_advertising_zero_cash_settlement();
RESET ROLE;
