SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,configuration.advertising_cash_netting_deductions,
 configuration.advertising_zero_cash_settlements,configuration.advertising_zero_cash_recoveries,configuration.advertising_split_credit_settlements,
 configuration.advertising_split_bank_credits,configuration.advertising_split_credit_recoveries,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN IF EXISTS(SELECT FROM configuration.advertising_split_credit_settlements) THEN
 RAISE check_violation USING MESSAGE='cannot remove used split-credit settlement history';END IF;END $$;
CREATE OR REPLACE VIEW configuration.advertising_accounting_receipts AS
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
CREATE OR REPLACE VIEW configuration.advertising_accounting_recoveries AS
SELECT d.netting_change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,d.original_change_id,d.reference,d.amount_minor,d.finalized_at
FROM configuration.advertising_cash_netting_deductions d
UNION ALL
SELECT settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at FROM configuration.advertising_zero_cash_recoveries;
CREATE OR REPLACE VIEW configuration.advertising_recovery_headers AS
SELECT n.change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,n.evidence_sha256,n.claims
FROM configuration.advertising_cash_nettings n
UNION ALL
SELECT z.change_id,'ZERO_CASH_SETTLEMENT',z.publisher_evidence_sha256,z.publisher_claims FROM configuration.advertising_zero_cash_settlements z;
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
CREATE OR REPLACE FUNCTION configuration.advertising_recovery_facts(p_tenant uuid,p_country text,p_receipt text)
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
DROP FUNCTION configuration.advertising_recovery_facts_before_split(uuid,text,text);
DROP TABLE configuration.advertising_split_credit_recoveries;
DROP TABLE configuration.advertising_split_bank_credits;
DROP TABLE configuration.advertising_split_credit_settlements;
DROP FUNCTION configuration.publish_advertising_split_credit_settlement();
DROP FUNCTION configuration.validate_advertising_split_credit_settlement();
RESET ROLE;
