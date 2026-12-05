SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_cash_netting_deductions,configuration.advertising_zero_cash_settlements,
 configuration.advertising_zero_cash_recoveries,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

CREATE VIEW configuration.advertising_accounting_recoveries AS
SELECT d.netting_change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,d.original_change_id,d.reference,d.amount_minor,d.finalized_at
FROM configuration.advertising_cash_netting_deductions d
UNION ALL
SELECT settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at FROM configuration.advertising_zero_cash_recoveries;
CREATE VIEW configuration.advertising_recovery_headers AS
SELECT n.change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,n.evidence_sha256,n.claims
FROM configuration.advertising_cash_nettings n
UNION ALL
SELECT z.change_id,'ZERO_CASH_SETTLEMENT',z.publisher_evidence_sha256,z.publisher_claims FROM configuration.advertising_zero_cash_settlements z;
REVOKE ALL ON configuration.advertising_accounting_recoveries,configuration.advertising_recovery_headers FROM PUBLIC;

CREATE FUNCTION configuration.advertising_zero_cash_source(p_change text)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT jsonb_build_object('kind','ZERO_CASH_SETTLEMENT','publisher_authority_id',z.publisher_authority_id,
 'publisher_settlement_reference',z.publisher_reference,'account_authority_id',z.account_authority_id,
 'account_confirmation_reference',z.account_reference,'publisher_evidence_sha256',z.publisher_evidence_sha256,
 'account_evidence_sha256',z.account_evidence_sha256,'gross_amount_minor',z.gross_amount_minor,
 'publisher_finalized_at_us',(extract(epoch FROM z.publisher_finalized_at)*1000000)::bigint,
 'account_finalized_at_us',(extract(epoch FROM z.account_finalized_at)*1000000)::bigint)
 FROM configuration.advertising_zero_cash_settlements z WHERE z.change_id=p_change;
$$;
REVOKE ALL ON FUNCTION configuration.advertising_zero_cash_source(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_zero_cash_source(text) TO planext4u_admin_runtime;

CREATE FUNCTION configuration.advertising_recovery_facts(p_tenant uuid,p_country text,p_receipt text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE original configuration.advertising_accounting_receipts%ROWTYPE; relevant text[];
 cash_in jsonb;cash_out jsonb;zero_in jsonb;zero_out jsonb;unsupported jsonb:='{"unsupported":true}';
BEGIN
 SELECT * INTO original FROM configuration.advertising_accounting_receipts WHERE change_id=p_receipt AND tenant_id=p_tenant AND country_code=p_country;
 IF NOT FOUND THEN RETURN unsupported; END IF;
 SELECT array_agg(settlement_change_id) INTO relevant FROM (
  SELECT h.settlement_change_id FROM configuration.advertising_recovery_headers h
  WHERE h.settlement_change_id=p_receipt
   OR h.settlement_change_id IN(SELECT d.settlement_change_id FROM configuration.advertising_accounting_recoveries d WHERE d.original_change_id=p_receipt)
   OR h.claims @> jsonb_build_object('scope',jsonb_build_object('tenant_id',p_tenant::text,'country_code',p_country,
    'provider',original.provider,'publisher_id',original.publisher_id,'settlement_account_id',original.settlement_account_id),
    'deductions',jsonb_build_array(jsonb_build_object('original_remittance_reference',original.publisher_reference)))
  ORDER BY h.settlement_change_id LIMIT 10002
 ) x;
 IF relevant IS NULL THEN
  IF original.receipt_kind='ZERO_CASH_SETTLEMENT' OR EXISTS(SELECT FROM configuration.advertising_cash_receipts c WHERE c.change_id=p_receipt AND c.netting_evidence_sha256 IS NOT NULL) THEN RETURN unsupported;END IF;
  RETURN jsonb_build_object('cash',NULL,'zero',NULL);
 END IF;
 IF p_country<>'IN' OR original.currency<>'INR' OR cardinality(relevant)>10001 THEN RETURN unsupported; END IF;
 IF EXISTS(
  SELECT FROM configuration.advertising_recovery_headers h
  JOIN configuration.advertising_accounting_receipts p ON p.change_id=h.settlement_change_id
  LEFT JOIN configuration.advertising_cash_receipts cash ON cash.change_id=p.change_id
  LEFT JOIN configuration.advertising_zero_cash_settlements zero ON zero.change_id=p.change_id
  WHERE h.settlement_change_id=ANY(relevant) AND (
   (p.tenant_id,p.country_code,p.provider,p.publisher_id,p.settlement_account_id,p.currency,p.publisher_authority_id,p.account_authority_id)
    IS DISTINCT FROM (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.publisher_authority_id,original.account_authority_id)
   OR h.evidence_sha256<>p.publisher_evidence_sha256
   OR h.claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',p.tenant_id::text,'country_code',p.country_code,'provider',p.provider,'publisher_id',p.publisher_id,'settlement_account_id',p.settlement_account_id)
   OR h.claims->>'authority_id' IS DISTINCT FROM p.publisher_authority_id OR h.claims->>'reference' IS DISTINCT FROM p.publisher_reference
   OR h.claims->>'currency' IS DISTINCT FROM p.currency OR h.claims->'amount_minor' IS DISTINCT FROM to_jsonb(p.cash_amount_minor)
   OR regexp_replace(h.claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM p.publisher_finalized_at
   OR h.claims->'gross_amount_minor' IS DISTINCT FROM to_jsonb(p.gross_amount_minor)
   OR (h.claims->>'gross_amount_minor')::numeric<>p.cash_amount_minor+(SELECT sum((d->>'amount_minor')::numeric) FROM jsonb_array_elements(h.claims->'deductions') d)
   OR jsonb_array_length(h.claims->'deductions') NOT BETWEEN 1 AND 50
   OR (SELECT count(DISTINCT d->>'reference') FROM jsonb_array_elements(h.claims->'deductions') d)<>jsonb_array_length(h.claims->'deductions')
   OR (SELECT count(*) FROM configuration.advertising_accounting_recoveries d WHERE d.settlement_change_id=h.settlement_change_id)<>jsonb_array_length(h.claims->'deductions')
   OR h.settlement_kind='CASH_NETTING' AND (cash.change_id IS NULL OR cash.netting_evidence_sha256 IS DISTINCT FROM h.evidence_sha256)
   OR h.settlement_kind='ZERO_CASH_SETTLEMENT' AND (zero.change_id IS NULL OR zero.account_claims->>'basis' IS DISTINCT FROM 'FULLY_OFFSET_NO_TRANSFER'
    OR zero.account_claims->'scope' IS DISTINCT FROM h.claims->'scope' OR zero.account_claims->>'authority_id' IS DISTINCT FROM p.account_authority_id
    OR zero.account_claims->>'reference' IS DISTINCT FROM p.account_reference OR zero.account_claims->>'publisher_authority_id' IS DISTINCT FROM p.publisher_authority_id
    OR zero.account_claims->>'publisher_settlement_reference' IS DISTINCT FROM p.publisher_reference OR zero.account_claims->>'publisher_evidence_sha256' IS DISTINCT FROM h.evidence_sha256
    OR zero.account_claims->>'currency' IS DISTINCT FROM p.currency OR zero.account_claims->'cash_amount_minor' IS DISTINCT FROM '0'::jsonb
    OR regexp_replace(zero.account_claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM p.account_finalized_at)
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims c WHERE c.authority_id=p.publisher_authority_id AND c.reference=p.publisher_reference)
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims c WHERE c.authority_id=p.account_authority_id AND c.reference=p.account_reference)
   OR EXISTS(
    SELECT FROM jsonb_array_elements(h.claims->'deductions') raw
    LEFT JOIN configuration.advertising_accounting_receipts o ON o.publisher_authority_id=p.publisher_authority_id AND o.publisher_reference=raw->>'original_remittance_reference'
    LEFT JOIN configuration.advertising_accounting_recoveries d ON d.settlement_change_id=h.settlement_change_id AND d.reference=raw->>'reference'
    WHERE o.change_id IS NULL OR d.original_change_id IS DISTINCT FROM o.change_id OR d.settlement_kind IS DISTINCT FROM h.settlement_kind
     OR d.amount_minor IS DISTINCT FROM (raw->>'amount_minor')::bigint
     OR d.finalized_at IS DISTINCT FROM regexp_replace(raw->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
     OR (o.tenant_id,o.country_code,o.provider,o.publisher_id,o.settlement_account_id,o.currency,o.account_authority_id)
      IS DISTINCT FROM (p.tenant_id,p.country_code,p.provider,p.publisher_id,p.settlement_account_id,p.currency,p.account_authority_id)
     OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims c WHERE c.authority_id=p.publisher_authority_id AND c.reference=d.reference)
   )
  )
 ) THEN RETURN unsupported;END IF;
 SELECT COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE settlement_change_id=p_receipt AND settlement_kind='CASH_NETTING'),'[]'::jsonb),
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE original_change_id=p_receipt AND settlement_kind='CASH_NETTING'),'[]'::jsonb),
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE settlement_change_id=p_receipt AND settlement_kind='ZERO_CASH_SETTLEMENT'),'[]'::jsonb),
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE original_change_id=p_receipt AND settlement_kind='ZERO_CASH_SETTLEMENT'),'[]'::jsonb)
 INTO cash_in,cash_out,zero_in,zero_out FROM (
  SELECT d.settlement_change_id,d.original_change_id,d.settlement_kind,d.reference,
   CASE WHEN d.settlement_kind='CASH_NETTING' THEN jsonb_build_object(
    'deposit',jsonb_build_object('remittance_authority_id',p.publisher_authority_id,'remittance_reference',p.publisher_reference,
     'bank_authority_id',p.account_authority_id,'bank_movement_reference',p.account_reference,'amount_minor',p.cash_amount_minor),
    'remittance_evidence_sha256',p.publisher_evidence_sha256,'bank_evidence_sha256',p.account_evidence_sha256,
    'original_remittance_reference',o.publisher_reference,'reference',d.reference,'amount_minor',d.amount_minor,
    'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint,'deposit_finalized_at_us',(extract(epoch FROM p.publisher_finalized_at)*1000000)::bigint,
    'deposit_settled_at_us',(extract(epoch FROM p.account_finalized_at)*1000000)::bigint)
   ELSE jsonb_build_object('settlement',configuration.advertising_zero_cash_source(p.change_id),'original_remittance_reference',o.publisher_reference,
    'reference',d.reference,'amount_minor',d.amount_minor,'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint) END AS facts
  FROM configuration.advertising_accounting_recoveries d JOIN configuration.advertising_accounting_receipts p ON p.change_id=d.settlement_change_id
  JOIN configuration.advertising_accounting_receipts o ON o.change_id=d.original_change_id
  WHERE d.settlement_change_id=ANY(relevant) AND (d.settlement_change_id=p_receipt OR d.original_change_id=p_receipt)
 ) x;
 IF jsonb_array_length(cash_in)+jsonb_array_length(zero_in)>50 OR jsonb_array_length(cash_out)+jsonb_array_length(zero_out)>10000 THEN RETURN unsupported;END IF;
 RETURN jsonb_build_object('cash',CASE WHEN jsonb_array_length(cash_in)+jsonb_array_length(cash_out)=0 THEN NULL ELSE jsonb_build_object('incoming',cash_in,'outgoing',cash_out) END,
  'zero',CASE WHEN jsonb_array_length(zero_in)+jsonb_array_length(zero_out)=0 THEN NULL ELSE jsonb_build_object('incoming',zero_in,'outgoing',zero_out) END);
END $$;
REVOKE ALL ON FUNCTION configuration.advertising_recovery_facts(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_recovery_facts(uuid,text,text) TO planext4u_admin_runtime;
CREATE OR REPLACE FUNCTION configuration.advertising_cash_netting_facts(p_tenant uuid,p_country text,p_receipt text)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT CASE WHEN facts?'unsupported' THEN facts ELSE NULLIF(facts->'cash','null'::jsonb) END
 FROM (SELECT configuration.advertising_recovery_facts(p_tenant,p_country,p_receipt) facts) f;
$$;

ALTER TABLE configuration.advertising_geographic_roots DROP CONSTRAINT advertising_geographic_roots_original_change_id_fkey;
ALTER TABLE configuration.advertising_geographic_roots ADD CONSTRAINT advertising_geographic_roots_original_change_id_fkey
 FOREIGN KEY(original_change_id) REFERENCES configuration.advertising_cash_change_claims(change_id) DEFERRABLE INITIALLY DEFERRED;
INSERT INTO configuration.advertising_geographic_roots(original_change_id,source_id,registered_at)
 SELECT change_id,source_id,recorded_at FROM configuration.advertising_zero_cash_settlements;
CREATE OR REPLACE FUNCTION configuration.fence_advertising_geographic_cash()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    IF TG_TABLE_NAME='advertising_cash_receipts' THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id) VALUES(NEW.change_id);
    ELSIF TG_TABLE_NAME='advertising_zero_cash_settlements' THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id,source_id,registered_at) VALUES(NEW.change_id,NEW.source_id,NEW.recorded_at);
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER advertising_zero_cash_geographic_fence AFTER INSERT ON configuration.advertising_zero_cash_settlements
 FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();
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
 COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AND NOT (f.facts?'unsupported')
  AND a.claims->'netting' IS NOT DISTINCT FROM NULLIF(f.facts->'cash','null'::jsonb)
  AND a.claims->'zero_cash_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'zero','null'::jsonb)
  AND a.claims->'zero_cash_original' IS NOT DISTINCT FROM configuration.advertising_zero_cash_source(r.change_id) AS cash_current
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id
LEFT JOIN LATERAL(SELECT configuration.advertising_recovery_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) f ON true;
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
RESET ROLE;
