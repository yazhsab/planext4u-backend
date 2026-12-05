SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,configuration.advertising_zero_cash_settlements,
 configuration.advertising_zero_cash_recoveries,configuration.advertising_split_credit_settlements,configuration.advertising_split_bank_credits,
 configuration.advertising_split_credit_recoveries,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN IF EXISTS(SELECT FROM configuration.advertising_geographic_allocations WHERE claims ?| ARRAY['split_credit_original','split_credit_recoveries']) THEN
 RAISE check_violation USING MESSAGE='cannot remove used split-credit geographic evidence';END IF;END $$;
CREATE OR REPLACE FUNCTION configuration.advertising_recovery_facts(p_tenant uuid,p_country text,p_receipt text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE original configuration.advertising_accounting_receipts%ROWTYPE;
BEGIN
 SELECT * INTO original FROM configuration.advertising_accounting_receipts WHERE change_id=p_receipt AND tenant_id=p_tenant AND country_code=p_country;
 IF NOT FOUND OR original.receipt_kind='SPLIT_CREDIT_SETTLEMENT' THEN RETURN '{"unsupported":true}'::jsonb;END IF;
 -- Keep the entire affected lineage ineligible until geographic evidence can
 -- explicitly represent every split credit. Signed raw headers also discover
 -- a damaged or missing derived recovery row.
 IF EXISTS(
  SELECT FROM configuration.advertising_recovery_headers h WHERE (
   h.settlement_change_id=p_receipt
   OR h.settlement_change_id IN(SELECT d.settlement_change_id FROM configuration.advertising_accounting_recoveries d WHERE d.original_change_id=p_receipt)
   OR h.claims @> jsonb_build_object('scope',jsonb_build_object('tenant_id',p_tenant::text,'country_code',p_country,'provider',original.provider,'publisher_id',original.publisher_id,'settlement_account_id',original.settlement_account_id),
    'deductions',jsonb_build_array(jsonb_build_object('original_remittance_reference',original.publisher_reference)))
  ) AND (h.settlement_kind='SPLIT_CREDIT_SETTLEMENT' OR EXISTS(
   SELECT FROM jsonb_array_elements(h.claims->'deductions') d JOIN configuration.advertising_split_credit_settlements s
    ON s.publisher_authority_id=h.claims->>'authority_id' AND s.publisher_reference=d->>'original_remittance_reference'
  ))
 ) THEN RETURN '{"unsupported":true}'::jsonb;END IF;
 RETURN configuration.advertising_recovery_facts_before_split(p_tenant,p_country,p_receipt);
END $$;
CREATE OR REPLACE FUNCTION configuration.validate_advertising_geographic_allocation()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    original configuration.advertising_accounting_receipts%ROWTYPE;
    head configuration.advertising_geographic_heads%ROWTYPE;
    remaining bigint;
    expected_adjustments jsonb;
    latest_effective timestamptz;
    expected_netting jsonb;
    recovery_facts jsonb;
    expected_zero jsonb;
    expected_original_zero jsonb;
    latest_netting_us bigint;
    total numeric;
    line_count bigint;
    distinct_count bigint;
BEGIN
    NEW.recorded_at:=clock_timestamp();
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    PERFORM 1 FROM configuration.advertising_geographic_roots WHERE original_change_id=NEW.original_change_id FOR UPDATE;
    SELECT * INTO original FROM configuration.advertising_accounting_receipts WHERE change_id=NEW.original_change_id;
    IF NOT FOUND OR original.tenant_id<>NEW.tenant_id OR original.country_code<>NEW.country_code THEN
        RAISE check_violation USING MESSAGE='advertising geography requires the original scoped credit',CONSTRAINT='advertising_geographic_scope';
    END IF;
    SELECT unadjusted_minor INTO remaining FROM configuration.advertising_cash_change_claims WHERE change_id=NEW.original_change_id FOR SHARE;
    SELECT * INTO head FROM configuration.advertising_geographic_heads WHERE original_change_id=NEW.original_change_id;
    IF NEW.revision<>COALESCE(head.revision,0)+1 THEN
        RAISE check_violation USING MESSAGE='advertising geography revision changed',CONSTRAINT='advertising_geographic_revision';
    END IF;
    SELECT COALESCE(jsonb_agg(jsonb_build_object(
        'remittance_authority_id',a.remittance_authority_id,'remittance_reference',a.remittance_reference,
        'bank_authority_id',a.bank_authority_id,'bank_movement_reference',a.bank_movement_reference,'amount_minor',a.amount_minor)
        ORDER BY a.remittance_reference COLLATE "C"),'[]'::jsonb),max(greatest(a.remittance_finalized_at,a.bank_settled_at))
    INTO expected_adjustments,latest_effective FROM configuration.advertising_cash_adjustments a WHERE a.original_change_id=NEW.original_change_id;
    latest_effective:=greatest(original.publisher_finalized_at,original.account_finalized_at,latest_effective);
    recovery_facts:=configuration.advertising_recovery_facts(NEW.tenant_id,NEW.country_code,NEW.original_change_id);
    IF recovery_facts?'unsupported' THEN RAISE check_violation USING MESSAGE='incomplete exact advertising recovery history'; END IF;
    expected_netting:=NULLIF(recovery_facts->'cash','null'::jsonb);
    expected_zero:=NULLIF(recovery_facts->'zero','null'::jsonb);
    expected_original_zero:=configuration.advertising_zero_cash_source(NEW.original_change_id);
    IF expected_netting IS NOT NULL THEN
        SELECT max(greatest((r->>'deposit_finalized_at_us')::bigint,(r->>'deposit_settled_at_us')::bigint))
        INTO latest_netting_us FROM jsonb_array_elements(COALESCE(expected_netting->'incoming','[]'::jsonb)||COALESCE(expected_netting->'outgoing','[]'::jsonb)) r;
        latest_effective:=greatest(latest_effective,timestamptz 'epoch'+latest_netting_us*interval '1 microsecond');
    END IF;
    IF expected_zero IS NOT NULL THEN
        SELECT max((r->'settlement'->>'account_finalized_at_us')::bigint) INTO latest_netting_us
        FROM jsonb_array_elements((expected_zero->'incoming')||(expected_zero->'outgoing')) r;
        latest_effective:=greatest(latest_effective,timestamptz 'epoch'+latest_netting_us*interval '1 microsecond');
    END IF;
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>(11+(CASE WHEN expected_netting IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_zero IS NULL THEN 0 ELSE 1 END))
        OR NEW.claims->'zero_cash_original' IS DISTINCT FROM expected_original_zero
        OR NEW.claims->'zero_cash_recoveries' IS DISTINCT FROM expected_zero
        OR NEW.claims->'netting' IS DISTINCT FROM expected_netting OR octet_length(NEW.claims::text)>16777216
        OR NEW.authority_id IN(original.publisher_authority_id,original.account_authority_id)
        OR NEW.claims->>'authority_id' IS DISTINCT FROM NEW.authority_id
        OR NEW.claims->>'reference' IS DISTINCT FROM NEW.reference
        OR NEW.claims->>'basis' IS DISTINCT FROM 'VERIFIED_GEOGRAPHIC_REVENUE'
        OR COALESCE(NEW.claims->>'basis_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
        OR NEW.claims->>'currency' IS DISTINCT FROM original.currency
        OR NEW.claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',original.tenant_id::text,'country_code',original.country_code,
            'provider',original.provider,'publisher_id',original.publisher_id,'settlement_account_id',original.settlement_account_id)
        OR NEW.claims->'original' IS DISTINCT FROM (CASE WHEN expected_original_zero IS NULL THEN jsonb_build_object('remittance_authority_id',original.publisher_authority_id,
            'remittance_reference',original.publisher_reference,'bank_authority_id',original.account_authority_id,
            'bank_movement_reference',original.account_reference,'amount_minor',original.cash_amount_minor)
            ELSE jsonb_build_object('remittance_authority_id','','remittance_reference','','bank_authority_id','','bank_movement_reference','','amount_minor',0) END)
        OR COALESCE(NEW.claims->'adjustments','[]'::jsonb) IS DISTINCT FROM expected_adjustments
        OR jsonb_typeof(NEW.claims->'net_amount_minor') IS DISTINCT FROM 'number'
        OR NEW.claims->>'net_amount_minor' IS DISTINCT FROM remaining::text
        OR NOT COALESCE(isfinite((NEW.claims->>'finalized_at')::timestamptz)
            AND (NEW.claims->>'finalized_at')::timestamptz BETWEEN latest_effective AND NEW.recorded_at,false)
        OR remaining NOT BETWEEN 0 AND 9007199254740991
        OR jsonb_typeof(NEW.claims->'lines') IS DISTINCT FROM 'array'
    THEN
        RAISE check_violation USING MESSAGE='geographic revenue evidence must match current verified net cash',CONSTRAINT='advertising_geographic_evidence';
    END IF;
    IF jsonb_array_length(NEW.claims->'lines') NOT BETWEEN 1 AND 100000 OR
        EXISTS(SELECT FROM jsonb_array_elements(NEW.claims->'lines') l
        WHERE jsonb_typeof(l) IS DISTINCT FROM 'object' OR l->>'postal_code' !~ '^[0-9]{4,10}$'
          OR jsonb_typeof(l->'postal_code') IS DISTINCT FROM 'string'
          OR jsonb_typeof(l->'amount_minor') IS DISTINCT FROM 'number'
          OR COALESCE(l->>'amount_minor','') !~ '^[0-9]+$' OR (l->>'amount_minor')::numeric>9007199254740991
          OR (SELECT count(*) FROM jsonb_object_keys(l))<>2)
    THEN
        RAISE check_violation USING MESSAGE='invalid bounded geographic revenue lines',CONSTRAINT='advertising_geographic_lines';
    END IF;
    SELECT sum((l->>'amount_minor')::numeric),count(*),count(DISTINCT l->>'postal_code') INTO total,line_count,distinct_count
    FROM jsonb_array_elements(NEW.claims->'lines') l;
    IF total<>remaining OR line_count<>distinct_count OR EXISTS(
        SELECT FROM configuration.advertising_geographic_line_identities prior_line WHERE prior_line.original_change_id=NEW.original_change_id
        AND NOT EXISTS(SELECT FROM jsonb_array_elements(NEW.claims->'lines') l WHERE l->>'postal_code'=prior_line.postal_code))
    THEN
        RAISE check_violation USING MESSAGE='geographic lines must conserve cash and preserve prior postal identities',CONSTRAINT='advertising_geographic_conservation';
    END IF;
    RETURN NEW;
END $$;
CREATE OR REPLACE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.cash_amount_minor AS original_minor,
 b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,a.claims,a.evidence_sha256,a.recorded_at,
 r.receipt_kind<>'SPLIT_CREDIT_SETTLEMENT' AND COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AND NOT (f.facts?'unsupported')
  AND a.claims->'netting' IS NOT DISTINCT FROM NULLIF(f.facts->'cash','null'::jsonb)
  AND a.claims->'zero_cash_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'zero','null'::jsonb)
  AND a.claims->'zero_cash_original' IS NOT DISTINCT FROM configuration.advertising_zero_cash_source(r.change_id) AS cash_current
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id
LEFT JOIN LATERAL(SELECT configuration.advertising_recovery_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) f ON true;
CREATE OR REPLACE VIEW configuration.advertising_geographic_allocation_lines AS
SELECT a.tenant_id,a.country_code,a.change_id,a.original_change_id,a.revision,c.currency,
       i.source_id,l.postal_code,l.amount_minor
FROM configuration.advertising_geographic_allocations a
JOIN configuration.advertising_cash_receipts c ON c.change_id=a.original_change_id
CROSS JOIN LATERAL jsonb_to_recordset(a.claims->'lines') AS l(postal_code text,amount_minor bigint)
JOIN configuration.advertising_geographic_line_identities i
  ON i.original_change_id=a.original_change_id AND i.postal_code=l.postal_code;
DROP FUNCTION configuration.advertising_split_credit_source(text);
DROP FUNCTION configuration.advertising_split_credit_evidence_valid(text);
DROP FUNCTION configuration.advertising_split_credit_geography_ready();
DROP FUNCTION configuration.advertising_split_claims_sha256(jsonb,boolean);
RESET ROLE;
