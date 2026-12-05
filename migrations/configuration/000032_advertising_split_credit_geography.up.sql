SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_cash_netting_deductions,configuration.advertising_zero_cash_settlements,
 configuration.advertising_zero_cash_recoveries,configuration.advertising_split_credit_settlements,
 configuration.advertising_split_bank_credits,configuration.advertising_split_credit_recoveries,
 configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

-- These claim fields contain only canonical opaque identifiers, integer minor
-- amounts and UTC RFC3339Nano strings. Rebuild the Go protocol's fixed field
-- order and sorted arrays independently of jsonb's object order. No admitted
-- string contains comma-space or colon-space; remove JSON encoder separators.
CREATE FUNCTION configuration.advertising_split_claims_sha256(p jsonb,p_account boolean)
RETURNS text LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to('p4u-advertising-cash-evidence-v1'||chr(10)||
  CASE WHEN p_account THEN 'FINAL_SPLIT_CREDIT_CONFIRMATION' ELSE 'FINAL_SPLIT_REMITTANCE' END||chr(10)||
  replace(replace(replace((CASE WHEN p_account THEN json_build_object(
   'scope',json_build_object('tenant_id',p#>>'{scope,tenant_id}','country_code',p#>>'{scope,country_code}','provider',p#>>'{scope,provider}','publisher_id',p#>>'{scope,publisher_id}','settlement_account_id',p#>>'{scope,settlement_account_id}'),
   'authority_id',p->>'authority_id','reference',p->>'reference','publisher_authority_id',p->>'publisher_authority_id',
   'publisher_remittance_reference',p->>'publisher_remittance_reference','publisher_evidence_sha256',p->>'publisher_evidence_sha256',
   'currency',p->>'currency','amount_minor',p->'amount_minor',
   'credits',(SELECT COALESCE(json_agg(json_build_object('transfer_reference',c->>'transfer_reference','bank_movement_reference',c->>'bank_movement_reference','amount_minor',c->'amount_minor','settled_at',c->>'settled_at') ORDER BY c->>'transfer_reference' COLLATE "C"),'[]'::json) FROM jsonb_array_elements(p->'credits') c),
   'finalized_at',p->>'finalized_at')
  ELSE json_build_object(
   'scope',json_build_object('tenant_id',p#>>'{scope,tenant_id}','country_code',p#>>'{scope,country_code}','provider',p#>>'{scope,provider}','publisher_id',p#>>'{scope,publisher_id}','settlement_account_id',p#>>'{scope,settlement_account_id}'),
   'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor','gross_amount_minor',p->'gross_amount_minor',
   'transfers',(SELECT COALESCE(json_agg(json_build_object('reference',t->>'reference','amount_minor',t->'amount_minor','issued_at',t->>'issued_at') ORDER BY t->>'reference' COLLATE "C"),'[]'::json) FROM jsonb_array_elements(p->'transfers') t),
   'deductions',(SELECT COALESCE(json_agg(json_build_object('original_remittance_reference',d->>'original_remittance_reference','reference',d->>'reference','amount_minor',d->'amount_minor','finalized_at',d->>'finalized_at') ORDER BY d->>'reference' COLLATE "C"),'[]'::json) FROM jsonb_array_elements(p->'deductions') d),
   'finalized_at',p->>'finalized_at') END)::text,', ',','),' :',':'),': ',':'),'UTF8')),'hex');
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_claims_sha256(jsonb,boolean) FROM PUBLIC;

CREATE FUNCTION configuration.advertising_split_credit_geography_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT COALESCE((SELECT count(*)=9 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
  tgrelid='configuration.advertising_split_credit_settlements'::regclass AND (
   tgname='advertising_split_credit_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_split_credit_settlement()') OR
   tgname='advertising_split_credit_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_split_credit_settlement()') OR
   tgname='advertising_split_credit_geographic_fence' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()') OR
   tgname='advertising_split_credit_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_credit_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_split_bank_credits'::regclass AND (
   tgname='advertising_split_bank_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_bank_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_split_credit_recoveries'::regclass AND (
   tgname='advertising_split_recovery_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_recovery_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))))
 AND (SELECT count(*)=4 FROM pg_proc p WHERE p.pronamespace='configuration'::regnamespace
  AND p.proname IN('advertising_split_claims_sha256','advertising_split_credit_evidence_valid','advertising_split_credit_source','advertising_split_credit_geography_ready')
  AND pg_get_userbyid(p.proowner)='planext4u_configuration_owner' AND 'search_path=pg_catalog'=ANY(p.proconfig)
  AND p.prosecdef=(p.proname<>'advertising_split_claims_sha256'))
 AND has_function_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_source(text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_transaction_runtime','configuration.advertising_split_credit_source(text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_fulfillment_runtime','configuration.advertising_split_credit_source(text)','EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_geography_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_split_credit_geography_ready() TO planext4u_admin_runtime;

CREATE FUNCTION configuration.advertising_split_credit_evidence_valid(p_change text)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE s configuration.advertising_split_credit_settlements%ROWTYPE; p jsonb;a jsonb;
 utc_time text:='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{0,8}[1-9])?Z$';
BEGIN
 SELECT * INTO s FROM configuration.advertising_split_credit_settlements WHERE change_id=p_change;
 IF NOT FOUND OR NOT configuration.advertising_split_credit_geography_ready() THEN RETURN false;END IF;
 p:=s.publisher_claims;a:=s.account_claims;
 IF s.country_code<>'IN' OR s.currency<>'INR' OR s.publisher_authority_id=s.account_authority_id
  OR s.cash_amount_minor NOT BETWEEN 1 AND 9007199254740991 OR s.gross_amount_minor NOT BETWEEN s.cash_amount_minor AND 9007199254740991
  OR jsonb_typeof(p) IS DISTINCT FROM 'object' OR jsonb_typeof(a) IS DISTINCT FROM 'object'
  OR (SELECT count(*) FROM jsonb_object_keys(p))<>9 OR (SELECT count(*) FROM jsonb_object_keys(a))<>10
  OR p->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',s.tenant_id::text,'country_code',s.country_code,'provider',s.provider,'publisher_id',s.publisher_id,'settlement_account_id',s.settlement_account_id)
  OR a->'scope' IS DISTINCT FROM p->'scope' OR p->>'authority_id' IS DISTINCT FROM s.publisher_authority_id OR p->>'reference' IS DISTINCT FROM s.publisher_reference
  OR a->>'authority_id' IS DISTINCT FROM s.account_authority_id OR a->>'reference' IS DISTINCT FROM s.account_reference
  OR a->>'publisher_authority_id' IS DISTINCT FROM s.publisher_authority_id OR a->>'publisher_remittance_reference' IS DISTINCT FROM s.publisher_reference
  OR a->>'publisher_evidence_sha256' IS DISTINCT FROM s.publisher_evidence_sha256
  OR p->>'currency' IS DISTINCT FROM s.currency OR a->>'currency' IS DISTINCT FROM s.currency
  OR p->'amount_minor' IS DISTINCT FROM to_jsonb(s.cash_amount_minor) OR a->'amount_minor' IS DISTINCT FROM p->'amount_minor'
  OR p->'gross_amount_minor' IS DISTINCT FROM to_jsonb(s.gross_amount_minor)
  OR jsonb_typeof(p->'transfers') IS DISTINCT FROM 'array' OR jsonb_typeof(p->'deductions') IS DISTINCT FROM 'array' OR jsonb_typeof(a->'credits') IS DISTINCT FROM 'array'
  OR COALESCE(p->>'finalized_at','') !~ utc_time OR COALESCE(a->>'finalized_at','') !~ utc_time
  OR NOT COALESCE(pg_input_is_valid(p->>'finalized_at','timestamptz') AND pg_input_is_valid(a->>'finalized_at','timestamptz'),false)
 THEN RETURN false;END IF;
 IF jsonb_array_length(p->'transfers') NOT BETWEEN 2 AND 50 OR jsonb_array_length(a->'credits')<>jsonb_array_length(p->'transfers')
  OR jsonb_array_length(p->'deductions') NOT BETWEEN 0 AND 50
  OR regexp_replace(p->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM s.publisher_finalized_at
  OR regexp_replace(a->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM s.account_finalized_at
  OR NOT COALESCE(isfinite(s.publisher_finalized_at) AND isfinite(s.account_finalized_at) AND isfinite(s.recorded_at)
   AND s.publisher_finalized_at<=s.account_finalized_at AND s.account_finalized_at<=s.recorded_at,false)
  OR configuration.advertising_split_claims_sha256(p,false) IS DISTINCT FROM s.publisher_evidence_sha256
  OR configuration.advertising_split_claims_sha256(a,true) IS DISTINCT FROM s.account_evidence_sha256
 THEN RETURN false;END IF;
 IF (SELECT sum((t->>'amount_minor')::numeric) FROM jsonb_array_elements(p->'transfers') t) IS DISTINCT FROM s.cash_amount_minor::numeric
  OR (SELECT sum((c->>'amount_minor')::numeric) FROM jsonb_array_elements(a->'credits') c) IS DISTINCT FROM s.cash_amount_minor::numeric
  OR s.gross_amount_minor::numeric<>s.cash_amount_minor+COALESCE((SELECT sum((d->>'amount_minor')::numeric) FROM jsonb_array_elements(p->'deductions') d),0)
  OR (SELECT count(DISTINCT t->>'reference') FROM jsonb_array_elements(p->'transfers') t)<>jsonb_array_length(p->'transfers')
  OR (SELECT count(DISTINCT c->>'transfer_reference') FROM jsonb_array_elements(a->'credits') c)<>jsonb_array_length(a->'credits')
  OR (SELECT count(DISTINCT c->>'bank_movement_reference') FROM jsonb_array_elements(a->'credits') c)<>jsonb_array_length(a->'credits')
  OR (SELECT count(*) FROM configuration.advertising_split_bank_credits WHERE settlement_change_id=s.change_id)<>jsonb_array_length(a->'credits')
 THEN RETURN false;END IF;
 IF EXISTS(SELECT FROM jsonb_array_elements(p->'transfers') t
  LEFT JOIN LATERAL(SELECT c FROM jsonb_array_elements(a->'credits') c WHERE c->>'transfer_reference'=t->>'reference') c ON true
  LEFT JOIN configuration.advertising_split_bank_credits b ON b.settlement_change_id=s.change_id AND b.transfer_reference=t->>'reference'
  WHERE jsonb_typeof(t) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(t))<>3
   OR jsonb_typeof(t->'reference') IS DISTINCT FROM 'string' OR COALESCE(t->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
   OR t->>'reference'=s.publisher_reference OR t->>'reference' IN(SELECT d->>'reference' FROM jsonb_array_elements(p->'deductions') d)
   OR t->>'reference' IN(SELECT d->>'original_remittance_reference' FROM jsonb_array_elements(p->'deductions') d)
   OR jsonb_typeof(t->'amount_minor') IS DISTINCT FROM 'number' OR COALESCE(t->>'amount_minor','') !~ '^[1-9][0-9]*$'
   OR (t->>'amount_minor')::numeric>s.cash_amount_minor OR COALESCE(t->>'issued_at','') !~ utc_time
   OR NOT COALESCE(pg_input_is_valid(t->>'issued_at','timestamptz'),false)
   OR jsonb_typeof(c.c) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(c.c))<>4
   OR jsonb_typeof(c.c->'transfer_reference') IS DISTINCT FROM 'string' OR jsonb_typeof(c.c->'bank_movement_reference') IS DISTINCT FROM 'string'
   OR COALESCE(c.c->>'bank_movement_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' OR c.c->>'bank_movement_reference'=s.account_reference
   OR c.c->'amount_minor' IS DISTINCT FROM t->'amount_minor' OR COALESCE(c.c->>'settled_at','') !~ utc_time
   OR NOT COALESCE(pg_input_is_valid(c.c->>'settled_at','timestamptz'),false)
   OR (regexp_replace(t->>'issued_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz<=s.publisher_finalized_at
    AND regexp_replace(t->>'issued_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz<=regexp_replace(c.c->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
    AND regexp_replace(c.c->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz<=s.account_finalized_at) IS NOT TRUE
   OR (b.bank_authority_id,b.bank_movement_reference,b.amount_minor,b.settled_at) IS DISTINCT FROM
    (s.account_authority_id,c.c->>'bank_movement_reference',(t->>'amount_minor')::bigint,regexp_replace(c.c->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz)
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=s.publisher_authority_id AND q.reference=t->>'reference')
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=s.account_authority_id AND q.reference=c.c->>'bank_movement_reference')
 ) THEN RETURN false;END IF;
 IF (SELECT count(DISTINCT d->>'reference') FROM jsonb_array_elements(p->'deductions') d)<>jsonb_array_length(p->'deductions') OR EXISTS(
  SELECT FROM jsonb_array_elements(p->'deductions') d WHERE jsonb_typeof(d) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(d))<>4
   OR jsonb_typeof(d->'original_remittance_reference') IS DISTINCT FROM 'string' OR COALESCE(d->>'original_remittance_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
   OR d->>'original_remittance_reference'=s.publisher_reference OR jsonb_typeof(d->'reference') IS DISTINCT FROM 'string'
   OR COALESCE(d->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' OR d->>'reference'=s.publisher_reference
   OR d->>'reference' IN(SELECT t->>'reference' FROM jsonb_array_elements(p->'transfers') t)
   OR d->>'reference' IN(SELECT x->>'original_remittance_reference' FROM jsonb_array_elements(p->'deductions') x)
   OR jsonb_typeof(d->'amount_minor') IS DISTINCT FROM 'number' OR COALESCE(d->>'amount_minor','') !~ '^[1-9][0-9]*$'
   OR (d->>'amount_minor')::numeric>s.gross_amount_minor-s.cash_amount_minor OR COALESCE(d->>'finalized_at','') !~ utc_time
   OR NOT COALESCE(pg_input_is_valid(d->>'finalized_at','timestamptz'),false)
   OR regexp_replace(d->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz>s.publisher_finalized_at
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=s.publisher_authority_id AND q.reference=d->>'reference')
 ) THEN RETURN false;END IF;
 IF (SELECT count(*) FROM configuration.advertising_accounting_receipts r WHERE r.change_id=s.change_id)<>1 THEN RETURN false;END IF;
 IF NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims q WHERE q.change_id=s.change_id)
  OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=s.publisher_authority_id AND q.reference=s.publisher_reference)
  OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=s.account_authority_id AND q.reference=s.account_reference)
 THEN RETURN false;END IF;
 RETURN true;
EXCEPTION WHEN data_exception THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_evidence_valid(text) FROM PUBLIC;

CREATE FUNCTION configuration.advertising_split_credit_source(p_change text)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT jsonb_build_object('kind','SPLIT_CREDIT_SETTLEMENT','publisher_authority_id',s.publisher_authority_id,
  'publisher_remittance_reference',s.publisher_reference,'account_authority_id',s.account_authority_id,'account_confirmation_reference',s.account_reference,
  'publisher_evidence_sha256',s.publisher_evidence_sha256,'account_evidence_sha256',s.account_evidence_sha256,
  'cash_amount_minor',s.cash_amount_minor,'gross_amount_minor',s.gross_amount_minor,'credit_count',jsonb_array_length(s.account_claims->'credits'),
  'publisher_finalized_at_us',(extract(epoch FROM s.publisher_finalized_at)*1000000)::bigint,'account_finalized_at_us',(extract(epoch FROM s.account_finalized_at)*1000000)::bigint)
 FROM configuration.advertising_split_credit_settlements s WHERE s.change_id=p_change AND configuration.advertising_split_credit_evidence_valid(s.change_id);
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_source(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_split_credit_source(text) TO planext4u_admin_runtime;

CREATE OR REPLACE FUNCTION configuration.advertising_recovery_facts(p_tenant uuid,p_country text,p_receipt text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE original configuration.advertising_accounting_receipts%ROWTYPE; relevant text[];
 cash_in jsonb;cash_out jsonb;zero_in jsonb;zero_out jsonb;split_in jsonb;split_out jsonb;unsupported jsonb:='{"unsupported":true}';
BEGIN
 SELECT * INTO original FROM configuration.advertising_accounting_receipts WHERE change_id=p_receipt AND tenant_id=p_tenant AND country_code=p_country;
 IF NOT FOUND THEN RETURN unsupported; END IF;
 IF original.receipt_kind='SPLIT_CREDIT_SETTLEMENT' AND NOT configuration.advertising_split_credit_evidence_valid(p_receipt) THEN RETURN unsupported;END IF;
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
  RETURN jsonb_build_object('cash',NULL,'zero',NULL,'split',NULL);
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
   OR (h.claims->>'gross_amount_minor')::numeric<>p.cash_amount_minor+COALESCE((SELECT sum((d->>'amount_minor')::numeric) FROM jsonb_array_elements(h.claims->'deductions') d),0)
   OR (h.settlement_kind='SPLIT_CREDIT_SETTLEMENT' AND jsonb_array_length(h.claims->'deductions') NOT BETWEEN 0 AND 50
    OR h.settlement_kind<>'SPLIT_CREDIT_SETTLEMENT' AND jsonb_array_length(h.claims->'deductions') NOT BETWEEN 1 AND 50)
   OR (SELECT count(DISTINCT d->>'reference') FROM jsonb_array_elements(h.claims->'deductions') d)<>jsonb_array_length(h.claims->'deductions')
   OR (SELECT count(*) FROM configuration.advertising_accounting_recoveries d WHERE d.settlement_change_id=h.settlement_change_id)<>jsonb_array_length(h.claims->'deductions')
   OR h.settlement_kind='CASH_NETTING' AND (cash.change_id IS NULL OR cash.netting_evidence_sha256 IS DISTINCT FROM h.evidence_sha256)
   OR h.settlement_kind='SPLIT_CREDIT_SETTLEMENT' AND NOT configuration.advertising_split_credit_evidence_valid(p.change_id)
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
     OR o.receipt_kind='SPLIT_CREDIT_SETTLEMENT' AND NOT configuration.advertising_split_credit_evidence_valid(o.change_id)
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
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE original_change_id=p_receipt AND settlement_kind='ZERO_CASH_SETTLEMENT'),'[]'::jsonb),
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE settlement_change_id=p_receipt AND settlement_kind='SPLIT_CREDIT_SETTLEMENT'),'[]'::jsonb),
  COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE original_change_id=p_receipt AND settlement_kind='SPLIT_CREDIT_SETTLEMENT'),'[]'::jsonb)
 INTO cash_in,cash_out,zero_in,zero_out,split_in,split_out FROM (
  SELECT d.settlement_change_id,d.original_change_id,d.settlement_kind,d.reference,
   CASE WHEN d.settlement_kind='CASH_NETTING' THEN jsonb_build_object(
    'deposit',jsonb_build_object('remittance_authority_id',p.publisher_authority_id,'remittance_reference',p.publisher_reference,
     'bank_authority_id',p.account_authority_id,'bank_movement_reference',p.account_reference,'amount_minor',p.cash_amount_minor),
    'remittance_evidence_sha256',p.publisher_evidence_sha256,'bank_evidence_sha256',p.account_evidence_sha256,
    'original_remittance_reference',o.publisher_reference,'reference',d.reference,'amount_minor',d.amount_minor,
    'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint,'deposit_finalized_at_us',(extract(epoch FROM p.publisher_finalized_at)*1000000)::bigint,
    'deposit_settled_at_us',(extract(epoch FROM p.account_finalized_at)*1000000)::bigint)
   WHEN d.settlement_kind='ZERO_CASH_SETTLEMENT' THEN jsonb_build_object('settlement',configuration.advertising_zero_cash_source(p.change_id),'original_remittance_reference',o.publisher_reference,
    'reference',d.reference,'amount_minor',d.amount_minor,'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint)
   ELSE jsonb_build_object('settlement',configuration.advertising_split_credit_source(p.change_id),'original_remittance_reference',o.publisher_reference,
    'reference',d.reference,'amount_minor',d.amount_minor,'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint) END AS facts
  FROM configuration.advertising_accounting_recoveries d JOIN configuration.advertising_accounting_receipts p ON p.change_id=d.settlement_change_id
  JOIN configuration.advertising_accounting_receipts o ON o.change_id=d.original_change_id
  WHERE d.settlement_change_id=ANY(relevant) AND (d.settlement_change_id=p_receipt OR d.original_change_id=p_receipt)
 ) x;
 IF jsonb_array_length(cash_in)+jsonb_array_length(zero_in)+jsonb_array_length(split_in)>50 OR jsonb_array_length(cash_out)+jsonb_array_length(zero_out)+jsonb_array_length(split_out)>10000 THEN RETURN unsupported;END IF;
 RETURN jsonb_build_object('cash',CASE WHEN jsonb_array_length(cash_in)+jsonb_array_length(cash_out)=0 THEN NULL ELSE jsonb_build_object('incoming',cash_in,'outgoing',cash_out) END,
  'zero',CASE WHEN jsonb_array_length(zero_in)+jsonb_array_length(zero_out)=0 THEN NULL ELSE jsonb_build_object('incoming',zero_in,'outgoing',zero_out) END,
  'split',CASE WHEN jsonb_array_length(split_in)+jsonb_array_length(split_out)=0 THEN NULL ELSE jsonb_build_object('incoming',split_in,'outgoing',split_out) END);
EXCEPTION WHEN data_exception THEN RETURN unsupported;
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
    expected_split jsonb;expected_original_split jsonb;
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
    expected_split:=NULLIF(recovery_facts->'split','null'::jsonb);
    expected_original_split:=configuration.advertising_split_credit_source(NEW.original_change_id);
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
    IF expected_split IS NOT NULL THEN
        SELECT max((r->'settlement'->>'account_finalized_at_us')::bigint) INTO latest_netting_us
        FROM jsonb_array_elements((expected_split->'incoming')||(expected_split->'outgoing')) r;
        latest_effective:=greatest(latest_effective,timestamptz 'epoch'+latest_netting_us*interval '1 microsecond');
    END IF;
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>(11+(CASE WHEN expected_netting IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_split IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_split IS NULL THEN 0 ELSE 1 END))
        OR NEW.claims->'split_credit_original' IS DISTINCT FROM expected_original_split
        OR NEW.claims->'split_credit_recoveries' IS DISTINCT FROM expected_split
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
        OR NEW.claims->'original' IS DISTINCT FROM (CASE WHEN expected_original_zero IS NULL AND expected_original_split IS NULL THEN jsonb_build_object('remittance_authority_id',original.publisher_authority_id,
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
  AND a.claims->'zero_cash_original' IS NOT DISTINCT FROM configuration.advertising_zero_cash_source(r.change_id)
  AND a.claims->'split_credit_original' IS NOT DISTINCT FROM split.split_original
  AND a.claims->'split_credit_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'split','null'::jsonb) AS cash_current
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id
LEFT JOIN LATERAL(SELECT configuration.advertising_recovery_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) f ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_split_credit_source(r.change_id) AS split_original OFFSET 0) split ON true;
CREATE OR REPLACE VIEW configuration.advertising_geographic_allocation_lines AS
SELECT a.tenant_id,a.country_code,a.change_id,a.original_change_id,a.revision,c.currency,
       i.source_id,l.postal_code,l.amount_minor
FROM configuration.advertising_geographic_allocations a
JOIN configuration.advertising_accounting_receipts c ON c.change_id=a.original_change_id
CROSS JOIN LATERAL jsonb_to_recordset(a.claims->'lines') AS l(postal_code text,amount_minor bigint)
JOIN configuration.advertising_geographic_line_identities i
  ON i.original_change_id=a.original_change_id AND i.postal_code=l.postal_code;
RESET ROLE;
