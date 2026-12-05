SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_cash_netting_deductions,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE configuration.advertising_zero_cash_settlements (
 change_id text COLLATE "C" PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
 tenant_id uuid NOT NULL,
 country_code text COLLATE "C" NOT NULL CHECK(country_code='IN'),
 provider text COLLATE "C" NOT NULL CHECK(provider ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 publisher_id text COLLATE "C" NOT NULL CHECK(publisher_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 settlement_account_id text COLLATE "C" NOT NULL CHECK(settlement_account_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
 request_sha256 text COLLATE "C" NOT NULL CHECK(request_sha256 ~ '^[a-f0-9]{64}$'),
 publisher_authority_id text COLLATE "C" NOT NULL CHECK(publisher_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 publisher_reference text COLLATE "C" NOT NULL CHECK(publisher_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 publisher_evidence_sha256 text COLLATE "C" NOT NULL CHECK(publisher_evidence_sha256 ~ '^[a-f0-9]{64}$'),
 publisher_finalized_at timestamptz NOT NULL CHECK(isfinite(publisher_finalized_at)),
 account_authority_id text COLLATE "C" NOT NULL CHECK(account_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 account_reference text COLLATE "C" NOT NULL CHECK(account_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 account_evidence_sha256 text COLLATE "C" NOT NULL CHECK(account_evidence_sha256 ~ '^[a-f0-9]{64}$'),
 account_finalized_at timestamptz NOT NULL CHECK(isfinite(account_finalized_at)),
 currency text COLLATE "C" NOT NULL CHECK(currency='INR'),
 gross_amount_minor bigint NOT NULL CHECK(gross_amount_minor BETWEEN 1 AND 9007199254740991),
 publisher_claims jsonb NOT NULL CHECK(jsonb_typeof(publisher_claims)='object' AND octet_length(publisher_claims::text)<=65536),
 account_claims jsonb NOT NULL CHECK(jsonb_typeof(account_claims)='object' AND octet_length(account_claims::text)<=4096),
 source_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
 recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(recorded_at)),
 CHECK(publisher_authority_id<>account_authority_id),
 UNIQUE(publisher_authority_id,publisher_reference),UNIQUE(account_authority_id,account_reference)
);
CREATE INDEX advertising_zero_cash_scope ON configuration.advertising_zero_cash_settlements(tenant_id,country_code,recorded_at DESC,change_id DESC);
CREATE INDEX advertising_zero_cash_claims ON configuration.advertising_zero_cash_settlements USING gin(publisher_claims jsonb_path_ops);

-- These lines involve a non-cash source as their parent or original. Positive
-- bank receipts and their existing recovery rows retain their original format.
CREATE TABLE configuration.advertising_zero_cash_recoveries (
 settlement_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 settlement_kind text COLLATE "C" NOT NULL CHECK(settlement_kind IN('ZERO_CASH_SETTLEMENT','CASH_NETTING')),
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 reference text COLLATE "C" NOT NULL CHECK(reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),
 finalized_at timestamptz NOT NULL CHECK(isfinite(finalized_at)),
 CHECK(settlement_change_id<>original_change_id),PRIMARY KEY(settlement_change_id,reference)
);
CREATE INDEX advertising_zero_cash_original ON configuration.advertising_zero_cash_recoveries(original_change_id,settlement_change_id);

-- Explicit source kinds distinguish a bank credit from a final no-transfer
-- acknowledgement. No zero-value bank receipt or bank movement is fabricated.
CREATE VIEW configuration.advertising_accounting_receipts AS
SELECT c.change_id,'CASH_CREDIT'::text AS receipt_kind,c.tenant_id,c.country_code,c.provider,c.publisher_id,c.settlement_account_id,c.currency,
 c.remittance_authority_id AS publisher_authority_id,c.remittance_reference AS publisher_reference,
 c.remittance_evidence_sha256 AS publisher_evidence_sha256,c.remittance_finalized_at AS publisher_finalized_at,
 c.bank_authority_id AS account_authority_id,c.bank_movement_reference AS account_reference,
 c.bank_evidence_sha256 AS account_evidence_sha256,c.bank_settled_at AS account_finalized_at,
 c.amount_minor AS cash_amount_minor,COALESCE((n.claims->>'gross_amount_minor')::bigint,c.amount_minor) AS gross_amount_minor,c.recorded_at
FROM configuration.advertising_cash_receipts c LEFT JOIN configuration.advertising_cash_nettings n ON n.change_id=c.change_id
UNION ALL
SELECT z.change_id,'ZERO_CASH_SETTLEMENT',z.tenant_id,z.country_code,z.provider,z.publisher_id,z.settlement_account_id,z.currency,
 z.publisher_authority_id,z.publisher_reference,z.publisher_evidence_sha256,z.publisher_finalized_at,
 z.account_authority_id,z.account_reference,z.account_evidence_sha256,z.account_finalized_at,0::bigint,z.gross_amount_minor,z.recorded_at
FROM configuration.advertising_zero_cash_settlements z;

CREATE FUNCTION configuration.validate_advertising_zero_cash_settlement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
 original configuration.advertising_accounting_receipts%ROWTYPE;
 deduction jsonb;
 effective timestamptz;
 remaining numeric;
 refs text[];
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
 NEW.recorded_at:=clock_timestamp();
 NEW.source_id:=gen_random_uuid();
 IF (SELECT count(*) FROM jsonb_object_keys(NEW.publisher_claims))<>8
  OR NEW.publisher_claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',NEW.tenant_id::text,'country_code',NEW.country_code,'provider',NEW.provider,'publisher_id',NEW.publisher_id,'settlement_account_id',NEW.settlement_account_id)
  OR NEW.publisher_claims->>'authority_id' IS DISTINCT FROM NEW.publisher_authority_id
  OR NEW.publisher_claims->>'reference' IS DISTINCT FROM NEW.publisher_reference
  OR NEW.publisher_claims->>'currency' IS DISTINCT FROM NEW.currency
  OR NEW.publisher_claims->'amount_minor' IS DISTINCT FROM '0'::jsonb
  OR NEW.publisher_claims->'gross_amount_minor' IS DISTINCT FROM to_jsonb(NEW.gross_amount_minor)
  OR jsonb_typeof(NEW.publisher_claims->'deductions') IS DISTINCT FROM 'array'
  OR NOT COALESCE(pg_input_is_valid(NEW.publisher_claims->>'finalized_at','timestamptz'),false)
  OR (SELECT count(*) FROM jsonb_object_keys(NEW.account_claims))<>10
  OR NEW.account_claims->'scope' IS DISTINCT FROM NEW.publisher_claims->'scope'
  OR NEW.account_claims->>'authority_id' IS DISTINCT FROM NEW.account_authority_id
  OR NEW.account_claims->>'reference' IS DISTINCT FROM NEW.account_reference
  OR NEW.account_claims->>'basis' IS DISTINCT FROM 'FULLY_OFFSET_NO_TRANSFER'
  OR NEW.account_claims->>'publisher_authority_id' IS DISTINCT FROM NEW.publisher_authority_id
  OR NEW.account_claims->>'publisher_settlement_reference' IS DISTINCT FROM NEW.publisher_reference
  OR NEW.account_claims->>'publisher_evidence_sha256' IS DISTINCT FROM NEW.publisher_evidence_sha256
  OR NEW.account_claims->>'currency' IS DISTINCT FROM NEW.currency
  OR NEW.account_claims->'cash_amount_minor' IS DISTINCT FROM '0'::jsonb
  OR NOT COALESCE(pg_input_is_valid(NEW.account_claims->>'finalized_at','timestamptz'),false)
 THEN RAISE check_violation USING MESSAGE='zero-cash settlement requires exact publisher and independent no-transfer evidence'; END IF;
 IF regexp_replace(NEW.publisher_claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM NEW.publisher_finalized_at
  OR regexp_replace(NEW.account_claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM NEW.account_finalized_at
  OR NOT COALESCE(NEW.publisher_finalized_at<=NEW.account_finalized_at AND NEW.account_finalized_at<=NEW.recorded_at,false)
  OR jsonb_array_length(NEW.publisher_claims->'deductions') NOT BETWEEN 1 AND 50
 THEN RAISE check_violation USING MESSAGE='invalid zero-cash settlement chronology or recovery count'; END IF;
 remaining:=NEW.gross_amount_minor;
 refs:=ARRAY[NEW.publisher_reference];
 SELECT refs||array_agg(d->>'original_remittance_reference') INTO refs FROM jsonb_array_elements(NEW.publisher_claims->'deductions') d;
 FOR deduction IN SELECT value FROM jsonb_array_elements(NEW.publisher_claims->'deductions') ORDER BY value->>'reference' COLLATE "C" LOOP
  IF jsonb_typeof(deduction) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(deduction))<>4
   OR jsonb_typeof(deduction->'original_remittance_reference') IS DISTINCT FROM 'string'
   OR COALESCE(deduction->>'original_remittance_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
   OR deduction->>'original_remittance_reference'=NEW.publisher_reference
   OR jsonb_typeof(deduction->'reference') IS DISTINCT FROM 'string'
   OR COALESCE(deduction->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
   OR deduction->>'reference'=ANY(refs)
   OR jsonb_typeof(deduction->'amount_minor') IS DISTINCT FROM 'number'
   OR COALESCE(deduction->>'amount_minor','') !~ '^[1-9][0-9]*$'
   OR (deduction->>'amount_minor')::numeric>remaining
   OR NOT COALESCE(pg_input_is_valid(deduction->>'finalized_at','timestamptz'),false)
  THEN RAISE check_violation USING MESSAGE='invalid exact non-cash recovery'; END IF;
  effective:=regexp_replace(deduction->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
  SELECT * INTO original FROM configuration.advertising_accounting_receipts r WHERE r.publisher_authority_id=NEW.publisher_authority_id AND r.publisher_reference=deduction->>'original_remittance_reference';
  IF NOT FOUND OR original.change_id=NEW.change_id
   OR (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.account_authority_id)
    IS DISTINCT FROM (NEW.tenant_id,NEW.country_code,NEW.provider,NEW.publisher_id,NEW.settlement_account_id,NEW.currency,NEW.account_authority_id)
   OR NOT COALESCE(isfinite(effective) AND effective BETWEEN original.publisher_finalized_at AND NEW.publisher_finalized_at
    AND original.account_finalized_at<=NEW.account_finalized_at AND original.recorded_at<=NEW.recorded_at,false)
  THEN RAISE check_violation USING MESSAGE='non-cash recovery must match its original scoped settlement'; END IF;
  refs:=refs||ARRAY[deduction->>'reference'];
  remaining:=remaining-(deduction->>'amount_minor')::numeric;
 END LOOP;
 IF remaining<>0 THEN RAISE check_violation USING MESSAGE='non-cash recoveries must equal the entire gross settlement'; END IF;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_zero_cash_settlement() FROM PUBLIC;

CREATE FUNCTION configuration.publish_advertising_zero_cash_settlement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE deduction jsonb; original_id text;
BEGIN
 INSERT INTO configuration.advertising_cash_change_claims(change_id,unadjusted_minor) VALUES(NEW.change_id,NEW.gross_amount_minor);
 INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
 SELECT authority_id,reference FROM (VALUES(NEW.publisher_authority_id,NEW.publisher_reference),(NEW.account_authority_id,NEW.account_reference)) AS v(authority_id,reference)
 ORDER BY authority_id COLLATE "C",reference COLLATE "C";
 FOR deduction IN SELECT value FROM jsonb_array_elements(NEW.publisher_claims->'deductions') ORDER BY value->>'reference' COLLATE "C" LOOP
  INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference) VALUES(NEW.publisher_authority_id,deduction->>'reference');
  SELECT change_id INTO original_id FROM configuration.advertising_accounting_receipts
   WHERE publisher_authority_id=NEW.publisher_authority_id AND publisher_reference=deduction->>'original_remittance_reference';
  UPDATE configuration.advertising_cash_change_claims SET unadjusted_minor=unadjusted_minor-(deduction->>'amount_minor')::bigint
   WHERE change_id=original_id AND unadjusted_minor>=(deduction->>'amount_minor')::bigint;
  IF NOT FOUND THEN RAISE check_violation USING MESSAGE='non-cash recoveries exceed remaining original earnings'; END IF;
 END LOOP;
 INSERT INTO configuration.advertising_zero_cash_recoveries(settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at)
 SELECT NEW.change_id,'ZERO_CASH_SETTLEMENT',r.change_id,d->>'reference',(d->>'amount_minor')::bigint,
  regexp_replace(d->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
 FROM jsonb_array_elements(NEW.publisher_claims->'deductions') d JOIN configuration.advertising_accounting_receipts r
  ON r.publisher_authority_id=NEW.publisher_authority_id AND r.publisher_reference=d->>'original_remittance_reference';
 RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.publish_advertising_zero_cash_settlement() FROM PUBLIC;

CREATE TRIGGER advertising_zero_cash_validate BEFORE INSERT ON configuration.advertising_zero_cash_settlements FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_zero_cash_settlement();
CREATE TRIGGER advertising_zero_cash_publish AFTER INSERT ON configuration.advertising_zero_cash_settlements FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_zero_cash_settlement();
CREATE TRIGGER advertising_zero_cash_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_zero_cash_settlements FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_zero_cash_no_truncate BEFORE TRUNCATE ON configuration.advertising_zero_cash_settlements FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_zero_recoveries_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_zero_cash_recoveries FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_zero_recoveries_no_truncate BEFORE TRUNCATE ON configuration.advertising_zero_cash_recoveries FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE OR REPLACE FUNCTION configuration.validate_advertising_cash_netting()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    credit configuration.advertising_cash_receipts%ROWTYPE;
    original configuration.advertising_accounting_receipts%ROWTYPE;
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
        SELECT * INTO original FROM configuration.advertising_accounting_receipts r
            WHERE r.publisher_authority_id=credit.remittance_authority_id
              AND r.publisher_reference=deduction->>'original_remittance_reference';
        IF NOT FOUND OR original.change_id=credit.change_id
            OR (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.account_authority_id)
                IS DISTINCT FROM (credit.tenant_id,credit.country_code,credit.provider,credit.publisher_id,credit.settlement_account_id,credit.currency,credit.bank_authority_id)
            OR NOT COALESCE(deduction_effective BETWEEN original.publisher_finalized_at AND effective,false)
            OR NOT isfinite(deduction_effective)
            OR original.account_finalized_at>credit.bank_settled_at OR original.recorded_at>credit.recorded_at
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
 SELECT NEW.change_id,r.change_id,d->>'reference',(d->>'amount_minor')::bigint,regexp_replace(d->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
 FROM configuration.advertising_cash_receipts incoming CROSS JOIN LATERAL jsonb_array_elements(NEW.claims->'deductions') d
 JOIN configuration.advertising_accounting_receipts r ON r.publisher_authority_id=incoming.remittance_authority_id AND r.publisher_reference=d->>'original_remittance_reference'
 WHERE incoming.change_id=NEW.change_id AND r.receipt_kind='CASH_CREDIT';
 INSERT INTO configuration.advertising_zero_cash_recoveries(settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at)
 SELECT NEW.change_id,'CASH_NETTING',r.change_id,d->>'reference',(d->>'amount_minor')::bigint,regexp_replace(d->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
 FROM configuration.advertising_cash_receipts incoming CROSS JOIN LATERAL jsonb_array_elements(NEW.claims->'deductions') d
 JOIN configuration.advertising_accounting_receipts r ON r.publisher_authority_id=incoming.remittance_authority_id AND r.publisher_reference=d->>'original_remittance_reference'
 WHERE incoming.change_id=NEW.change_id AND r.receipt_kind='ZERO_CASH_SETTLEMENT';
 RETURN NULL;
END $$;

CREATE OR REPLACE VIEW configuration.advertising_cash_accounting_balances AS
SELECT r.change_id AS original_change_id,r.cash_amount_minor,r.gross_amount_minor,b.remaining_minor
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
WHERE r.receipt_kind='CASH_CREDIT';
CREATE OR REPLACE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.amount_minor AS original_minor,
    b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,
    a.claims,a.evidence_sha256,a.recorded_at,
    COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false)
        AND a.claims->'netting' IS NOT DISTINCT FROM configuration.advertising_cash_netting_facts(r.tenant_id,r.country_code,r.change_id)
        AND NOT EXISTS(SELECT FROM configuration.advertising_zero_cash_recoveries z WHERE z.original_change_id=r.change_id OR z.settlement_change_id=r.change_id) AS cash_current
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
JOIN configuration.advertising_geographic_line_identities i ON i.original_change_id=s.original_change_id AND i.postal_code=l->>'postal_code'
UNION ALL
SELECT 'ADVERTISING',z.source_id,z.tenant_id,z.country_code,NULL::uuid,z.recorded_at,''::text,z.currency,b.remaining_minor,false,
 jsonb_build_object('recognition_version','advertising-zero-cash-v1','original_change_id',z.change_id,'allocation_change_id',NULL,'receipt_kind','ZERO_CASH_SETTLEMENT')
FROM configuration.advertising_zero_cash_settlements z JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=z.change_id;

REVOKE ALL ON configuration.advertising_zero_cash_settlements,configuration.advertising_zero_cash_recoveries,configuration.advertising_accounting_receipts FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_zero_cash_settlements TO planext4u_admin_runtime;
GRANT SELECT ON configuration.advertising_zero_cash_recoveries,configuration.advertising_accounting_receipts TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.advertising_zero_cash_settlements IS 'Final fully-offset advertising settlements with independent no-transfer confirmation. These are not bank cash receipts. Geographic recognition requires a complete recovery witness.';
RESET ROLE;
