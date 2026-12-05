SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_zero_cash_settlements,configuration.advertising_split_credit_settlements,
 configuration.advertising_cash_change_claims,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

-- A fee/tax approval annotates one existing settlement. It never changes the
-- original cash, recovery capacity, bank evidence or recognition basis.
CREATE TABLE configuration.advertising_fee_tax_statements (
 change_id text COLLATE "C" PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 tenant_id uuid NOT NULL CHECK(tenant_id<>'00000000-0000-0000-0000-000000000000'),country_code text COLLATE "C" NOT NULL CHECK(country_code='IN'),
 provider text COLLATE "C" NOT NULL CHECK(provider ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 publisher_id text COLLATE "C" NOT NULL CHECK(publisher_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 settlement_account_id text COLLATE "C" NOT NULL CHECK(settlement_account_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 revision integer NOT NULL CHECK(revision BETWEEN 1 AND 10000),
 previous_change_id text COLLATE "C",
 requested_by uuid NOT NULL CHECK(requested_by<>'00000000-0000-0000-0000-000000000000'),
 approved_by uuid NOT NULL CHECK(requested_by<>approved_by AND approved_by<>'00000000-0000-0000-0000-000000000000'),
 reason text NOT NULL CHECK(octet_length(reason) BETWEEN 8 AND 500 AND reason !~ '^[[:space:]]|[[:space:]]$'),
 request_sha256 text COLLATE "C" NOT NULL CHECK(request_sha256 ~ '^[a-f0-9]{64}$'),
 statement_authority_id text COLLATE "C" NOT NULL CHECK(statement_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 statement_reference text COLLATE "C" NOT NULL CHECK(statement_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 statement_evidence_sha256 text COLLATE "C" NOT NULL CHECK(statement_evidence_sha256 ~ '^[a-f0-9]{64}$'),
 confirmation_authority_id text COLLATE "C" NOT NULL CHECK(confirmation_authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 confirmation_reference text COLLATE "C" NOT NULL CHECK(confirmation_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 confirmation_evidence_sha256 text COLLATE "C" NOT NULL CHECK(confirmation_evidence_sha256 ~ '^[a-f0-9]{64}$'),
 statement_claims jsonb NOT NULL CHECK(jsonb_typeof(statement_claims)='object' AND octet_length(statement_claims::text)<=65536),
 confirmation_claims jsonb NOT NULL CHECK(jsonb_typeof(confirmation_claims)='object' AND octet_length(confirmation_claims::text)<=4096),
 recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(recorded_at)),
 CHECK(change_id<>original_change_id AND statement_authority_id<>confirmation_authority_id),
 CHECK((revision=1 AND previous_change_id IS NULL) OR (revision>1 AND previous_change_id ~ '^change-[a-f0-9]{64}$')),
 UNIQUE(original_change_id,revision),UNIQUE(statement_authority_id,statement_reference),UNIQUE(confirmation_authority_id,confirmation_reference)
);
CREATE INDEX advertising_fee_tax_scope ON configuration.advertising_fee_tax_statements(tenant_id,country_code,original_change_id,revision DESC);

-- Private copies make a missing or substituted public receipt detectable.
-- Proof occupancy is separate from cash-source occupancy: an issued statement
-- may annotate its original opaque reference without consuming that cash again.
CREATE TABLE configuration.advertising_fee_tax_claims (
 change_id text COLLATE "C" PRIMARY KEY REFERENCES configuration.advertising_cash_change_claims(change_id) DEFERRABLE INITIALLY DEFERRED,
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 revision integer NOT NULL CHECK(revision BETWEEN 1 AND 10000),previous_change_id text COLLATE "C",
 receipt jsonb NOT NULL CHECK(jsonb_typeof(receipt)='object'),UNIQUE(original_change_id,revision)
);
CREATE TABLE configuration.advertising_fee_tax_proof_claims (
 authority_id text COLLATE "C" NOT NULL,reference text COLLATE "C" NOT NULL,
 purpose text COLLATE "C" NOT NULL CHECK(purpose IN('STATEMENT','CONFIRMATION')),
 change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_fee_tax_claims(change_id) DEFERRABLE INITIALLY DEFERRED,
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 PRIMARY KEY(authority_id,reference),UNIQUE(change_id,purpose)
);
REVOKE ALL ON configuration.advertising_fee_tax_statements,configuration.advertising_fee_tax_claims,configuration.advertising_fee_tax_proof_claims FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_fee_tax_statements TO planext4u_admin_runtime;

CREATE FUNCTION configuration.advertising_fee_tax_scope(p jsonb)
RETURNS json LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
 SELECT json_build_object('tenant_id',p->>'tenant_id','country_code',p->>'country_code','provider',p->>'provider',
  'publisher_id',p->>'publisher_id','settlement_account_id',p->>'settlement_account_id');
$$;
CREATE FUNCTION configuration.advertising_fee_tax_time_valid(p text)
RETURNS boolean LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog SET TimeZone='UTC' AS $$
 SELECT COALESCE(p ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{0,8}[1-9])?Z$'
  AND substring(p FROM 12 FOR 2)<='23' AND substring(p FROM 15 FOR 2)<='59' AND substring(p FROM 18 FOR 2)<='59'
  AND pg_input_is_valid(p,'timestamptz') AND CASE WHEN pg_input_is_valid(p,'timestamptz') THEN
  extract(epoch FROM regexp_replace(p,'(\.[0-9]{6})[0-9]+','\1')::timestamptz)*1000000 BETWEEN 1 AND 9007199254740991 ELSE false END,false);
$$;

-- Match the fixed Go protocol order, independent of JSON key order.
-- Every admitted string here is an opaque identifier or canonical UTC time;
-- those values cannot contain JSON encoder separator whitespace.
CREATE FUNCTION configuration.advertising_fee_tax_claims_sha256(p jsonb,p_confirmation boolean)
RETURNS text LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to('p4u-advertising-cash-evidence-v1'||chr(10)||
 CASE WHEN p_confirmation THEN 'FINAL_FEE_TAX_CONFIRMATION' ELSE 'FINAL_FEE_TAX_STATEMENT' END||chr(10)||
 replace(replace(replace((CASE WHEN p_confirmation THEN json_build_object(
  'scope',configuration.advertising_fee_tax_scope(p->'scope'),'authority_id',p->>'authority_id','reference',p->>'reference',
  'publisher_authority_id',p->>'publisher_authority_id','statement_reference',p->>'statement_reference',
  'statement_evidence_sha256',p->>'statement_evidence_sha256','accounting_policy_reference',p->>'accounting_policy_reference',
  'recognition_basis',p->>'recognition_basis','currency',p->>'currency','confirmed_at',p->>'confirmed_at')
 ELSE json_build_object(
  'scope',configuration.advertising_fee_tax_scope(p->'scope'),'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency',
  'original',json_build_object('kind',p#>>'{original,kind}','publisher_authority_id',p#>>'{original,publisher_authority_id}',
   'publisher_reference',p#>>'{original,publisher_reference}','publisher_evidence_sha256',p#>>'{original,publisher_evidence_sha256}',
   'account_authority_id',p#>>'{original,account_authority_id}','account_reference',p#>>'{original,account_reference}',
   'account_evidence_sha256',p#>>'{original,account_evidence_sha256}','cash_amount_minor',p#>'{original,cash_amount_minor}',
   'accounting_amount_minor',p#>'{original,accounting_amount_minor}','credit_count',p#>'{original,credit_count}',
   'publisher_finalized_at',p#>>'{original,publisher_finalized_at}','account_finalized_at',p#>>'{original,account_finalized_at}'),
  'gross_amount_minor',p->'gross_amount_minor','charges',(SELECT COALESCE(json_agg(
   CASE WHEN c->>'kind'='TAX' THEN json_build_object('reference',c->>'reference','kind',c->>'kind','treatment',c->>'treatment',
    'document_reference',c->>'document_reference','tax_jurisdiction',c->>'tax_jurisdiction','amount_minor',c->'amount_minor','assessed_at',c->>'assessed_at')
   ELSE json_build_object('reference',c->>'reference','kind',c->>'kind','treatment',c->>'treatment','document_reference',c->>'document_reference',
    'amount_minor',c->'amount_minor','assessed_at',c->>'assessed_at') END ORDER BY c->>'reference' COLLATE "C"),'[]'::json)
   FROM jsonb_array_elements(p->'charges') c),'finalized_at',p->>'finalized_at') END)::text,', ',','),' :',':'),': ',':'),'UTF8')),'hex');
$$;

CREATE FUNCTION configuration.advertising_fee_tax_original_sha256(p jsonb,p_status text)
RETURNS text LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to('p4u-advertising-cash-evidence-v1'||chr(10)||p_status||chr(10)||
 replace(replace(replace((CASE p_status
 WHEN 'FINAL' THEN json_build_object('scope',configuration.advertising_fee_tax_scope(p->'scope'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor','finalized_at',p->>'finalized_at')
 WHEN 'SETTLED_CREDIT' THEN json_build_object('scope',configuration.advertising_fee_tax_scope(p->'scope'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor',
  'remittance_authority_id',p->>'remittance_authority_id','remittance_reference',p->>'remittance_reference','settled_at',p->>'settled_at')
 WHEN 'FINAL_NON_CASH_CONFIRMATION' THEN json_build_object('scope',configuration.advertising_fee_tax_scope(p->'scope'),
  'authority_id',p->>'authority_id','reference',p->>'reference','basis',p->>'basis','publisher_authority_id',p->>'publisher_authority_id',
  'publisher_settlement_reference',p->>'publisher_settlement_reference','publisher_evidence_sha256',p->>'publisher_evidence_sha256',
  'currency',p->>'currency','cash_amount_minor',p->'cash_amount_minor','finalized_at',p->>'finalized_at')
 WHEN 'FINAL_NETTED_REMITTANCE' THEN json_build_object('scope',configuration.advertising_fee_tax_scope(p->'scope'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor','gross_amount_minor',p->'gross_amount_minor',
  'deductions',(SELECT json_agg(json_build_object('original_remittance_reference',d->>'original_remittance_reference','reference',d->>'reference',
   'amount_minor',d->'amount_minor','finalized_at',d->>'finalized_at') ORDER BY d->>'reference' COLLATE "C") FROM jsonb_array_elements(p->'deductions') d),
  'finalized_at',p->>'finalized_at')
 WHEN 'FINAL_ZERO_CASH_SETTLEMENT' THEN json_build_object('scope',configuration.advertising_fee_tax_scope(p->'scope'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor','gross_amount_minor',p->'gross_amount_minor',
  'deductions',(SELECT json_agg(json_build_object('original_remittance_reference',d->>'original_remittance_reference','reference',d->>'reference',
   'amount_minor',d->'amount_minor','finalized_at',d->>'finalized_at') ORDER BY d->>'reference' COLLATE "C") FROM jsonb_array_elements(p->'deductions') d),
  'finalized_at',p->>'finalized_at') END)::text,', ',','),' :',':'),': ',':'),'UTF8')),'hex');
$$;

CREATE FUNCTION configuration.advertising_fee_tax_original_valid(p_change text,p_scope jsonb,s jsonb)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE r configuration.advertising_accounting_receipts%ROWTYPE; p jsonb;a jsonb;kind text;net_hash text;facts jsonb;d jsonb;
BEGIN
 SELECT * INTO r FROM configuration.advertising_accounting_receipts WHERE change_id=p_change;
 IF NOT FOUND OR r.country_code<>'IN' OR r.currency<>'INR' OR r.publisher_authority_id=r.account_authority_id
  OR p_scope IS DISTINCT FROM jsonb_build_object('tenant_id',r.tenant_id::text,'country_code',r.country_code,'provider',r.provider,'publisher_id',r.publisher_id,'settlement_account_id',r.settlement_account_id)
  OR jsonb_typeof(s) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(s))<>12
  OR NOT COALESCE(configuration.advertising_fee_tax_time_valid(s->>'publisher_finalized_at') AND configuration.advertising_fee_tax_time_valid(s->>'account_finalized_at'),false)
 THEN RETURN false;END IF;
 SELECT netting_evidence_sha256 INTO net_hash FROM configuration.advertising_cash_receipts WHERE change_id=p_change;
 kind:=CASE WHEN r.receipt_kind='CASH_CREDIT' THEN CASE WHEN net_hash IS NULL THEN 'CASH_RECEIPT' ELSE 'NETTED_DEPOSIT' END ELSE r.receipt_kind END;
 IF kind='NETTED_DEPOSIT' THEN SELECT claims INTO p FROM configuration.advertising_cash_nettings WHERE change_id=p_change;
 ELSIF kind='ZERO_CASH_SETTLEMENT' THEN SELECT publisher_claims,account_claims INTO p,a FROM configuration.advertising_zero_cash_settlements WHERE change_id=p_change;
 ELSIF kind='SPLIT_CREDIT_SETTLEMENT' THEN SELECT publisher_claims,account_claims INTO p,a FROM configuration.advertising_split_credit_settlements WHERE change_id=p_change;
 END IF;
 IF s IS DISTINCT FROM jsonb_build_object('kind',kind,'publisher_authority_id',r.publisher_authority_id,'publisher_reference',r.publisher_reference,
  'publisher_evidence_sha256',r.publisher_evidence_sha256,'account_authority_id',r.account_authority_id,'account_reference',r.account_reference,
  'account_evidence_sha256',r.account_evidence_sha256,'cash_amount_minor',r.cash_amount_minor,'accounting_amount_minor',r.gross_amount_minor,
  'credit_count',CASE WHEN kind='SPLIT_CREDIT_SETTLEMENT' THEN jsonb_array_length(a->'credits') WHEN kind='ZERO_CASH_SETTLEMENT' THEN 0 ELSE 1 END,
  'publisher_finalized_at',s->>'publisher_finalized_at','account_finalized_at',s->>'account_finalized_at')
  OR regexp_replace(s->>'publisher_finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM r.publisher_finalized_at
  OR regexp_replace(s->>'account_finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM r.account_finalized_at
  OR configuration.advertising_split_debit_utc_nanos(s->>'publisher_finalized_at')>extract(epoch FROM r.recorded_at)*1000000000
  OR configuration.advertising_split_debit_utc_nanos(s->>'account_finalized_at')>extract(epoch FROM r.recorded_at)*1000000000
  OR NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims WHERE change_id=p_change AND unadjusted_minor IS NOT NULL)
  OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims WHERE authority_id=r.publisher_authority_id AND reference=r.publisher_reference)
  OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims WHERE authority_id=r.account_authority_id AND reference=r.account_reference)
 THEN RETURN false;END IF;
 facts:=configuration.advertising_recovery_facts(r.tenant_id,r.country_code,p_change);
 IF facts IS NULL OR facts?'unsupported' OR COALESCE(configuration.advertising_split_credit_debit_facts(r.tenant_id,r.country_code,p_change)?'unsupported',false) THEN RETURN false;END IF;
 IF kind IN('NETTED_DEPOSIT','ZERO_CASH_SETTLEMENT') THEN
  IF (SELECT count(*) FROM jsonb_object_keys(p))<>8 OR jsonb_typeof(p->'deductions') IS DISTINCT FROM 'array'
   OR EXISTS(SELECT FROM jsonb_each(p) e WHERE e.key IN('authority_id','reference','currency','finalized_at') AND jsonb_typeof(e.value)<>'string')
  THEN RETURN false;END IF;
  FOR d IN SELECT value FROM jsonb_array_elements(p->'deductions') LOOP
   IF jsonb_typeof(d) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(d))<>4
    OR jsonb_typeof(d->'reference') IS DISTINCT FROM 'string' OR jsonb_typeof(d->'original_remittance_reference') IS DISTINCT FROM 'string'
    OR NOT COALESCE(configuration.advertising_fee_tax_time_valid(d->>'finalized_at'),false)
   THEN RETURN false;END IF;
  END LOOP;
  IF kind='ZERO_CASH_SETTLEMENT' AND ((SELECT count(*) FROM jsonb_object_keys(a))<>10
   OR EXISTS(SELECT FROM jsonb_each(a) e WHERE e.key NOT IN('scope','cash_amount_minor') AND jsonb_typeof(e.value)<>'string'))
  THEN RETURN false;END IF;
 END IF;
 IF kind IN('CASH_RECEIPT','NETTED_DEPOSIT') THEN
  a:=jsonb_build_object('scope',p_scope,'authority_id',r.account_authority_id,'reference',r.account_reference,'currency',r.currency,'amount_minor',r.cash_amount_minor,
   'remittance_authority_id',r.publisher_authority_id,'remittance_reference',r.publisher_reference,'settled_at',s->>'account_finalized_at');
  IF configuration.advertising_fee_tax_original_sha256(a,'SETTLED_CREDIT') IS DISTINCT FROM r.account_evidence_sha256 THEN RETURN false;END IF;
  IF kind='CASH_RECEIPT' THEN
   IF EXISTS(SELECT FROM configuration.advertising_cash_nettings WHERE change_id=p_change) THEN RETURN false;END IF;
   p:=jsonb_build_object('scope',p_scope,'authority_id',r.publisher_authority_id,'reference',r.publisher_reference,'currency',r.currency,'amount_minor',r.cash_amount_minor,'finalized_at',s->>'publisher_finalized_at');
   RETURN r.cash_amount_minor=r.gross_amount_minor AND configuration.advertising_fee_tax_original_sha256(p,'FINAL')=r.publisher_evidence_sha256;
  END IF;
  RETURN net_hash=r.publisher_evidence_sha256 AND p->>'finalized_at'=s->>'publisher_finalized_at'
   AND configuration.advertising_fee_tax_original_sha256(p,'FINAL_NETTED_REMITTANCE')=r.publisher_evidence_sha256;
 ELSIF kind='ZERO_CASH_SETTLEMENT' THEN
  RETURN p->>'finalized_at'=s->>'publisher_finalized_at' AND a->>'finalized_at'=s->>'account_finalized_at'
   AND configuration.advertising_fee_tax_original_sha256(p,'FINAL_ZERO_CASH_SETTLEMENT')=r.publisher_evidence_sha256
   AND configuration.advertising_fee_tax_original_sha256(a,'FINAL_NON_CASH_CONFIRMATION')=r.account_evidence_sha256;
 ELSIF kind='SPLIT_CREDIT_SETTLEMENT' THEN
  RETURN p->>'finalized_at'=s->>'publisher_finalized_at' AND a->>'finalized_at'=s->>'account_finalized_at'
   AND configuration.advertising_split_credit_evidence_valid(p_change);
 END IF;
 RETURN false;
EXCEPTION WHEN data_exception THEN RETURN false;
END $$;

CREATE FUNCTION configuration.advertising_fee_tax_fields_valid(s configuration.advertising_fee_tax_statements)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE p jsonb:=s.statement_claims;a jsonb:=s.confirmation_claims;scope jsonb;c jsonb;remaining numeric;effective numeric;
 ref_pattern text:='^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$';
BEGIN
 scope:=jsonb_build_object('tenant_id',s.tenant_id::text,'country_code',s.country_code,'provider',s.provider,'publisher_id',s.publisher_id,'settlement_account_id',s.settlement_account_id);
 IF s.country_code<>'IN' OR jsonb_typeof(p) IS DISTINCT FROM 'object' OR jsonb_typeof(a) IS DISTINCT FROM 'object'
  OR (SELECT count(*) FROM jsonb_object_keys(p))<>8 OR (SELECT count(*) FROM jsonb_object_keys(a))<>10
  OR NOT p ?& ARRAY['scope','authority_id','reference','currency','original','gross_amount_minor','charges','finalized_at']
  OR NOT a ?& ARRAY['scope','authority_id','reference','publisher_authority_id','statement_reference','statement_evidence_sha256','accounting_policy_reference','recognition_basis','currency','confirmed_at']
  OR EXISTS(SELECT FROM jsonb_each(p) e WHERE e.key NOT IN('scope','original','gross_amount_minor','charges') AND jsonb_typeof(e.value)<>'string')
  OR EXISTS(SELECT FROM jsonb_each(a) e WHERE e.key<>'scope' AND jsonb_typeof(e.value)<>'string')
  OR p->'scope' IS DISTINCT FROM scope OR a->'scope' IS DISTINCT FROM scope
  OR p->>'authority_id' IS DISTINCT FROM s.statement_authority_id OR p->>'reference' IS DISTINCT FROM s.statement_reference
  OR a->>'authority_id' IS DISTINCT FROM s.confirmation_authority_id OR a->>'reference' IS DISTINCT FROM s.confirmation_reference
  OR p#>>'{original,publisher_authority_id}' IS DISTINCT FROM s.statement_authority_id
  OR p#>>'{original,account_authority_id}' IS DISTINCT FROM s.confirmation_authority_id
  OR a->>'publisher_authority_id' IS DISTINCT FROM s.statement_authority_id OR a->>'statement_reference' IS DISTINCT FROM s.statement_reference
  OR a->>'statement_evidence_sha256' IS DISTINCT FROM s.statement_evidence_sha256
  OR p->>'currency' IS DISTINCT FROM 'INR' OR a->>'currency' IS DISTINCT FROM 'INR'
  OR a->>'recognition_basis' IS DISTINCT FROM 'NET_SETTLED_CASH'
  OR jsonb_typeof(a->'accounting_policy_reference') IS DISTINCT FROM 'string' OR COALESCE(a->>'accounting_policy_reference','') !~ ref_pattern
  OR NOT COALESCE(configuration.advertising_fee_tax_time_valid(p->>'finalized_at') AND configuration.advertising_fee_tax_time_valid(a->>'confirmed_at'),false)
  OR jsonb_typeof(p->'gross_amount_minor') IS DISTINCT FROM 'number' OR COALESCE(p->>'gross_amount_minor','') !~ '^[1-9][0-9]*$'
  OR jsonb_typeof(p->'charges') IS DISTINCT FROM 'array'
 THEN RETURN false;END IF;
 IF NOT COALESCE(configuration.advertising_fee_tax_original_valid(s.original_change_id,scope,p->'original'),false) THEN RETURN false;END IF;
 effective:=configuration.advertising_split_debit_utc_nanos(p->>'finalized_at');
 IF jsonb_array_length(p->'charges')>50 OR (p->>'gross_amount_minor')::numeric NOT BETWEEN (p#>>'{original,accounting_amount_minor}')::numeric AND 9007199254740991
  OR effective<configuration.advertising_split_debit_utc_nanos(p#>>'{original,publisher_finalized_at}')
  OR configuration.advertising_split_debit_utc_nanos(a->>'confirmed_at')<greatest(effective,configuration.advertising_split_debit_utc_nanos(p#>>'{original,account_finalized_at}'))
  OR configuration.advertising_split_debit_utc_nanos(a->>'confirmed_at')>extract(epoch FROM s.recorded_at)*1000000000
  OR (SELECT count(DISTINCT line->>'reference') FROM jsonb_array_elements(p->'charges') line)<>jsonb_array_length(p->'charges')
 THEN RETURN false;END IF;
 remaining:=(p->>'gross_amount_minor')::numeric-(p#>>'{original,accounting_amount_minor}')::numeric;
 FOR c IN SELECT value FROM jsonb_array_elements(p->'charges') LOOP
  IF jsonb_typeof(c) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(c))<>(CASE WHEN c->>'kind'='TAX' THEN 7 ELSE 6 END)
   OR NOT c ?& ARRAY['reference','kind','treatment','document_reference','amount_minor','assessed_at']
   OR EXISTS(SELECT FROM jsonb_each(c) e WHERE e.key IN('reference','kind','treatment','document_reference','tax_jurisdiction','assessed_at') AND jsonb_typeof(e.value)<>'string')
   OR COALESCE(c->>'reference','') !~ ref_pattern OR COALESCE(c->>'document_reference','') !~ ref_pattern
   OR jsonb_typeof(c->'amount_minor') IS DISTINCT FROM 'number' OR COALESCE(c->>'amount_minor','') !~ '^[1-9][0-9]*$'
   OR NOT COALESCE(configuration.advertising_fee_tax_time_valid(c->>'assessed_at'),false)
  THEN RETURN false;END IF;
  IF (c->>'amount_minor')::numeric>remaining OR configuration.advertising_split_debit_utc_nanos(c->>'assessed_at')>effective
   OR NOT(CASE c->>'kind' WHEN 'FEE' THEN c->>'treatment'='EXPENSE' AND NOT c?'tax_jurisdiction'
    WHEN 'TAX' THEN c->>'treatment' IN('EXPENSE','RECOVERABLE_ASSET') AND COALESCE(c->>'tax_jurisdiction','') ~ '^[A-Z]{2}$' ELSE false END)
  THEN RETURN false;END IF;
  remaining:=remaining-(c->>'amount_minor')::numeric;
 END LOOP;
 RETURN COALESCE(remaining=0 AND configuration.advertising_fee_tax_claims_sha256(p,false)=s.statement_evidence_sha256
  AND configuration.advertising_fee_tax_claims_sha256(a,true)=s.confirmation_evidence_sha256,false);
EXCEPTION WHEN data_exception THEN RETURN false;
END $$;

CREATE FUNCTION configuration.advertising_fee_tax_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT configuration.advertising_split_credit_debits_ready()
 AND has_table_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_statements','SELECT')
 AND has_table_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_statements','INSERT')
 AND NOT has_table_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_statements','UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_statements','UPDATE')
 AND NOT has_any_column_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_claims','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_table_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_claims','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND NOT has_any_column_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_proof_claims','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_table_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_proof_claims','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND (SELECT count(*)=9 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
  tgrelid='configuration.advertising_fee_tax_statements'::regclass AND (
   tgname='advertising_fee_tax_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_fee_tax_statement()') OR
   tgname='advertising_fee_tax_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_fee_tax_statement()') OR
   tgname='advertising_fee_tax_fence' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()') OR
   tgname='advertising_fee_tax_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_fee_tax_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_fee_tax_claims'::regclass AND (
   tgname='advertising_fee_tax_claims_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_fee_tax_claims_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_fee_tax_proof_claims'::regclass AND (
   tgname='advertising_fee_tax_proofs_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_fee_tax_proofs_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))))
 AND (SELECT count(*)=11 FROM pg_proc p WHERE p.pronamespace='configuration'::regnamespace
  AND p.proname IN('advertising_fee_tax_scope','advertising_fee_tax_time_valid','advertising_fee_tax_claims_sha256','advertising_fee_tax_original_sha256',
   'advertising_fee_tax_original_valid','advertising_fee_tax_fields_valid','advertising_fee_tax_ready','advertising_fee_tax_history_valid',
   'advertising_fee_tax_facts','validate_advertising_fee_tax_statement','publish_advertising_fee_tax_statement')
  AND pg_get_userbyid(p.proowner)='planext4u_configuration_owner' AND 'search_path=pg_catalog'=ANY(p.proconfig)
  AND p.prosecdef=(p.proname NOT IN('advertising_fee_tax_scope','advertising_fee_tax_time_valid','advertising_fee_tax_claims_sha256','advertising_fee_tax_original_sha256')))
 AND position('advertising_fee_tax_facts' IN pg_get_functiondef(to_regprocedure('configuration.validate_advertising_geographic_allocation()')))>0
 AND position('advertising_fee_tax_facts' IN pg_get_viewdef('configuration.advertising_geographic_status'::regclass))>0
 AND has_function_privilege('planext4u_admin_runtime','configuration.advertising_fee_tax_facts(uuid,text,text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_transaction_runtime','configuration.advertising_fee_tax_facts(uuid,text,text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_fulfillment_runtime','configuration.advertising_fee_tax_facts(uuid,text,text)','EXECUTE');
$$;

CREATE FUNCTION configuration.advertising_fee_tax_history_valid(p_original text)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE n integer;lo integer;hi integer;
BEGIN
 IF NOT configuration.advertising_fee_tax_ready() THEN RETURN false;END IF;
 SELECT count(*),min(revision),max(revision) INTO n,lo,hi FROM configuration.advertising_fee_tax_claims WHERE original_change_id=p_original;
 IF n>10000 OR n>0 AND (lo<>1 OR hi<>n) THEN RETURN false;END IF;
 IF EXISTS(SELECT FROM configuration.advertising_fee_tax_statements s FULL JOIN configuration.advertising_fee_tax_claims c USING(change_id)
  WHERE (s.original_change_id=p_original OR c.original_change_id=p_original) AND (s.change_id IS NULL OR c.change_id IS NULL
   OR c.receipt IS DISTINCT FROM to_jsonb(s) OR (s.original_change_id,s.revision,s.previous_change_id) IS DISTINCT FROM(c.original_change_id,c.revision,c.previous_change_id)
   OR NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims g WHERE g.change_id=c.change_id AND g.unadjusted_minor IS NULL)
   OR NOT EXISTS(SELECT FROM configuration.advertising_fee_tax_proof_claims g WHERE g.change_id=c.change_id AND g.original_change_id=c.original_change_id AND g.purpose='STATEMENT' AND g.authority_id=s.statement_authority_id AND g.reference=s.statement_reference)
   OR NOT EXISTS(SELECT FROM configuration.advertising_fee_tax_proof_claims g WHERE g.change_id=c.change_id AND g.original_change_id=c.original_change_id AND g.purpose='CONFIRMATION' AND g.authority_id=s.confirmation_authority_id AND g.reference=s.confirmation_reference)))
  OR EXISTS(SELECT FROM configuration.advertising_fee_tax_proof_claims p LEFT JOIN configuration.advertising_fee_tax_claims c USING(change_id)
   WHERE p.original_change_id=p_original AND (c.change_id IS NULL OR c.original_change_id<>p.original_change_id))
  OR EXISTS(SELECT FROM(SELECT revision,previous_change_id,lag(change_id) OVER(ORDER BY revision) AS previous FROM configuration.advertising_fee_tax_claims WHERE original_change_id=p_original) h WHERE previous_change_id IS DISTINCT FROM previous)
 THEN RETURN false;END IF;
 RETURN true;
END $$;

CREATE FUNCTION configuration.advertising_fee_tax_facts(p_tenant uuid,p_country text,p_original text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE s configuration.advertising_fee_tax_statements%ROWTYPE;
BEGIN
 IF NOT EXISTS(SELECT FROM configuration.advertising_accounting_receipts WHERE change_id=p_original AND tenant_id=p_tenant AND country_code=p_country)
  OR NOT configuration.advertising_fee_tax_history_valid(p_original) THEN RETURN '{"unsupported":true}';END IF;
 SELECT * INTO s FROM configuration.advertising_fee_tax_statements WHERE original_change_id=p_original ORDER BY revision DESC LIMIT 1;
 IF NOT FOUND THEN RETURN NULL;END IF;
 IF NOT COALESCE(configuration.advertising_fee_tax_fields_valid(s),false) THEN RETURN '{"unsupported":true}';END IF;
 RETURN jsonb_build_object('change_id',s.change_id,'revision',s.revision,'statement_authority_id',s.statement_authority_id,'statement_reference',s.statement_reference,
  'statement_evidence_sha256',s.statement_evidence_sha256,'confirmation_authority_id',s.confirmation_authority_id,'confirmation_reference',s.confirmation_reference,
  'confirmation_evidence_sha256',s.confirmation_evidence_sha256,'accounting_policy_reference',s.confirmation_claims->>'accounting_policy_reference',
  'recognition_basis',s.confirmation_claims->>'recognition_basis','gross_amount_minor',s.statement_claims->'gross_amount_minor',
  'cash_amount_minor',s.statement_claims#>'{original,cash_amount_minor}','accounting_amount_minor',s.statement_claims#>'{original,accounting_amount_minor}',
  'fee_expense_minor',(SELECT COALESCE(sum((c->>'amount_minor')::bigint),0) FROM jsonb_array_elements(s.statement_claims->'charges') c WHERE c->>'kind'='FEE'),
  'tax_expense_minor',(SELECT COALESCE(sum((c->>'amount_minor')::bigint),0) FROM jsonb_array_elements(s.statement_claims->'charges') c WHERE c->>'kind'='TAX' AND c->>'treatment'='EXPENSE'),
  'tax_receivable_minor',(SELECT COALESCE(sum((c->>'amount_minor')::bigint),0) FROM jsonb_array_elements(s.statement_claims->'charges') c WHERE c->>'kind'='TAX' AND c->>'treatment'='RECOVERABLE_ASSET'),
  'statement_finalized_at',s.statement_claims->>'finalized_at','confirmed_at',s.confirmation_claims->>'confirmed_at');
END $$;

CREATE FUNCTION configuration.validate_advertising_fee_tax_statement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE head configuration.advertising_fee_tax_claims%ROWTYPE;
BEGIN
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0));
 PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
 NEW.recorded_at:=clock_timestamp();
 IF NOT COALESCE(configuration.advertising_fee_tax_history_valid(NEW.original_change_id) AND configuration.advertising_fee_tax_fields_valid(NEW),false)
 THEN RAISE check_violation USING MESSAGE='fee/tax approval requires exact original evidence and intact private history';END IF;
 SELECT * INTO head FROM configuration.advertising_fee_tax_claims WHERE original_change_id=NEW.original_change_id ORDER BY revision DESC LIMIT 1;
 IF NEW.revision<>COALESCE(head.revision,0)+1 OR NEW.previous_change_id IS DISTINCT FROM head.change_id
 THEN RAISE check_violation USING MESSAGE='fee/tax approval revision changed',CONSTRAINT='advertising_fee_tax_revision';END IF;
 IF head.change_id IS NOT NULL AND (
  configuration.advertising_split_debit_utc_nanos(NEW.statement_claims->>'finalized_at')<configuration.advertising_split_debit_utc_nanos(head.receipt#>>'{statement_claims,finalized_at}')
  OR configuration.advertising_split_debit_utc_nanos(NEW.confirmation_claims->>'confirmed_at')<configuration.advertising_split_debit_utc_nanos(head.receipt#>>'{confirmation_claims,confirmed_at}'))
 THEN RAISE check_violation USING MESSAGE='fee/tax revision cannot replace a newer final source';END IF;
 RETURN NEW;
END $$;
CREATE FUNCTION configuration.publish_advertising_fee_tax_statement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
BEGIN
 INSERT INTO configuration.advertising_cash_change_claims(change_id) VALUES(NEW.change_id);
 INSERT INTO configuration.advertising_fee_tax_claims(change_id,original_change_id,revision,previous_change_id,receipt)
 VALUES(NEW.change_id,NEW.original_change_id,NEW.revision,NEW.previous_change_id,to_jsonb(NEW));
 INSERT INTO configuration.advertising_fee_tax_proof_claims(authority_id,reference,purpose,change_id,original_change_id)
 SELECT authority_id,reference,purpose,NEW.change_id,NEW.original_change_id FROM(VALUES(NEW.statement_authority_id,NEW.statement_reference,'STATEMENT'),
  (NEW.confirmation_authority_id,NEW.confirmation_reference,'CONFIRMATION')) g(authority_id,reference,purpose) ORDER BY authority_id COLLATE "C",reference COLLATE "C";
 RETURN NULL;
END $$;

CREATE TRIGGER advertising_fee_tax_validate BEFORE INSERT ON configuration.advertising_fee_tax_statements FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_fee_tax_statement();
CREATE TRIGGER advertising_fee_tax_publish AFTER INSERT ON configuration.advertising_fee_tax_statements FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_fee_tax_statement();
CREATE TRIGGER advertising_fee_tax_fence AFTER INSERT ON configuration.advertising_fee_tax_statements FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();
CREATE TRIGGER advertising_fee_tax_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_fee_tax_statements FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_fee_tax_no_truncate BEFORE TRUNCATE ON configuration.advertising_fee_tax_statements FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_fee_tax_claims_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_fee_tax_claims FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_fee_tax_claims_no_truncate BEFORE TRUNCATE ON configuration.advertising_fee_tax_claims FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_fee_tax_proofs_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_fee_tax_proof_claims FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_fee_tax_proofs_no_truncate BEFORE TRUNCATE ON configuration.advertising_fee_tax_proof_claims FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

REVOKE ALL ON FUNCTION configuration.advertising_fee_tax_scope(jsonb),configuration.advertising_fee_tax_time_valid(text),
 configuration.advertising_fee_tax_claims_sha256(jsonb,boolean),configuration.advertising_fee_tax_original_sha256(jsonb,text),
 configuration.advertising_fee_tax_original_valid(text,jsonb,jsonb),configuration.advertising_fee_tax_fields_valid(configuration.advertising_fee_tax_statements),
 configuration.advertising_fee_tax_ready(),configuration.advertising_fee_tax_history_valid(text),configuration.advertising_fee_tax_facts(uuid,text,text),
 configuration.validate_advertising_fee_tax_statement(),configuration.publish_advertising_fee_tax_statement() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_fee_tax_ready(),configuration.advertising_fee_tax_facts(uuid,text,text) TO planext4u_admin_runtime;

-- Fee revisions are current geographic authority even when settled cash is unchanged.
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
    expected_split jsonb;expected_original_split jsonb;expected_split_debits jsonb;
    expected_fee jsonb;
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
    expected_split_debits:=configuration.advertising_split_credit_debit_facts(NEW.tenant_id,NEW.country_code,NEW.original_change_id);
    expected_fee:=configuration.advertising_fee_tax_facts(NEW.tenant_id,NEW.country_code,NEW.original_change_id);
    IF expected_fee?'unsupported' THEN RAISE check_violation USING MESSAGE='incomplete exact fee/tax approval history';END IF;
    IF expected_fee IS NOT NULL AND (
      NOT COALESCE(configuration.advertising_fee_tax_time_valid(NEW.claims->>'finalized_at'),false)
      OR configuration.advertising_split_debit_utc_nanos(NEW.claims->>'finalized_at')<greatest(
        configuration.advertising_split_debit_utc_nanos(expected_fee->>'statement_finalized_at'),
        configuration.advertising_split_debit_utc_nanos(expected_fee->>'confirmed_at')))
    THEN RAISE check_violation USING MESSAGE='geographic allocation predates exact fee/tax confirmation';END IF;

    IF expected_split_debits?'unsupported' THEN RAISE check_violation USING MESSAGE='incomplete exact split bank debit history';END IF;
    IF COALESCE(jsonb_array_length(expected_split_debits),0)+COALESCE(jsonb_array_length(recovery_facts#>'{cash,outgoing}'),0)+COALESCE(jsonb_array_length(recovery_facts#>'{zero,outgoing}'),0)+COALESCE(jsonb_array_length(recovery_facts#>'{split,outgoing}'),0)>10000 THEN RAISE check_violation USING MESSAGE='split debit and recovery witnesses exceed bounded complete history';END IF;
    IF expected_split_debits IS NOT NULL THEN
      SELECT max(greatest((d->>'publisher_finalized_at_us')::bigint,(d->>'bank_settled_at_us')::bigint)) INTO latest_netting_us FROM jsonb_array_elements(expected_split_debits) d;
      latest_effective:=greatest(latest_effective,timestamptz 'epoch'+latest_netting_us*interval '1 microsecond');
    END IF;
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
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>(11+(CASE WHEN expected_netting IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_split IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_split IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_split_debits IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_fee IS NULL THEN 0 ELSE 1 END))
        OR NEW.claims->'fee_tax' IS DISTINCT FROM expected_fee
        OR NEW.claims->'split_credit_debits' IS DISTINCT FROM expected_split_debits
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
 b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,current_state.claims,a.evidence_sha256,a.recorded_at,
 current_state.cash_current
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id
LEFT JOIN LATERAL(SELECT configuration.advertising_recovery_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) f ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_split_credit_source(r.change_id) AS split_original OFFSET 0) split ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_split_credit_debit_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) d ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_fee_tax_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) fee ON true
-- The JSON lines depend on this subquery's claims slot. This keeps owner
-- currentness ahead of line expansion while retaining tenant predicate pushdown.
LEFT JOIN LATERAL(SELECT a.claims,
 COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AND NOT (f.facts?'unsupported')
  AND a.claims->'netting' IS NOT DISTINCT FROM NULLIF(f.facts->'cash','null'::jsonb)
  AND a.claims->'zero_cash_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'zero','null'::jsonb)
  AND a.claims->'zero_cash_original' IS NOT DISTINCT FROM configuration.advertising_zero_cash_source(r.change_id)
  AND a.claims->'split_credit_original' IS NOT DISTINCT FROM split.split_original
  AND a.claims->'split_credit_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'split','null'::jsonb)
  AND NOT COALESCE(d.facts?'unsupported',false) AND a.claims->'split_credit_debits' IS NOT DISTINCT FROM d.facts
  AND NOT COALESCE(fee.facts?'unsupported',false)
  AND a.claims->'fee_tax' IS NOT DISTINCT FROM fee.facts AS cash_current OFFSET 0) current_state ON true;
RESET ROLE;
