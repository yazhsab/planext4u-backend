SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_cash_netting_deductions,configuration.advertising_zero_cash_settlements,
 configuration.advertising_zero_cash_recoveries,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE configuration.advertising_split_credit_settlements (
 change_id text COLLATE "C" PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
 tenant_id uuid NOT NULL,country_code text COLLATE "C" NOT NULL CHECK(country_code='IN'),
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
 cash_amount_minor bigint NOT NULL CHECK(cash_amount_minor BETWEEN 1 AND 9007199254740991),
 gross_amount_minor bigint NOT NULL CHECK(gross_amount_minor BETWEEN cash_amount_minor AND 9007199254740991),
 publisher_claims jsonb NOT NULL CHECK(jsonb_typeof(publisher_claims)='object' AND octet_length(publisher_claims::text)<=65536),
 account_claims jsonb NOT NULL CHECK(jsonb_typeof(account_claims)='object' AND octet_length(account_claims::text)<=65536),
 source_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(recorded_at)),
 CHECK(publisher_authority_id<>account_authority_id),
 UNIQUE(publisher_authority_id,publisher_reference),UNIQUE(account_authority_id,account_reference),UNIQUE(change_id,account_authority_id)
);
CREATE INDEX advertising_split_credit_scope ON configuration.advertising_split_credit_settlements(tenant_id,country_code,recorded_at DESC,change_id DESC);
CREATE INDEX advertising_split_credit_claims ON configuration.advertising_split_credit_settlements USING gin(publisher_claims jsonb_path_ops);

CREATE TABLE configuration.advertising_split_bank_credits (
 settlement_change_id text COLLATE "C" NOT NULL,
 transfer_reference text COLLATE "C" NOT NULL CHECK(transfer_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 bank_authority_id text COLLATE "C" NOT NULL,
 bank_movement_reference text COLLATE "C" NOT NULL CHECK(bank_movement_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),settled_at timestamptz NOT NULL CHECK(isfinite(settled_at)),
 PRIMARY KEY(settlement_change_id,transfer_reference),UNIQUE(bank_authority_id,bank_movement_reference),
 FOREIGN KEY(settlement_change_id,bank_authority_id) REFERENCES configuration.advertising_split_credit_settlements(change_id,account_authority_id)
);
CREATE TABLE configuration.advertising_split_credit_recoveries (
 settlement_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_split_credit_settlements(change_id),
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_cash_change_claims(change_id),
 reference text COLLATE "C" NOT NULL CHECK(reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),finalized_at timestamptz NOT NULL CHECK(isfinite(finalized_at)),
 CHECK(settlement_change_id<>original_change_id),PRIMARY KEY(settlement_change_id,reference)
);
CREATE INDEX advertising_split_credit_original ON configuration.advertising_split_credit_recoveries(original_change_id,settlement_change_id);

CREATE FUNCTION configuration.validate_advertising_split_credit_settlement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE transfer jsonb; credit jsonb; deduction jsonb; refs text[]; bank_refs text[]; remaining numeric; effective timestamptz; issued timestamptz;
 original configuration.advertising_accounting_receipts%ROWTYPE;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
 NEW.recorded_at:=clock_timestamp();NEW.source_id:=gen_random_uuid();
 IF (SELECT count(*) FROM jsonb_object_keys(NEW.publisher_claims))<>9
  OR NEW.publisher_claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',NEW.tenant_id::text,'country_code',NEW.country_code,'provider',NEW.provider,'publisher_id',NEW.publisher_id,'settlement_account_id',NEW.settlement_account_id)
  OR NEW.publisher_claims->>'authority_id' IS DISTINCT FROM NEW.publisher_authority_id OR NEW.publisher_claims->>'reference' IS DISTINCT FROM NEW.publisher_reference
  OR NEW.publisher_claims->>'currency' IS DISTINCT FROM NEW.currency OR NEW.publisher_claims->'amount_minor' IS DISTINCT FROM to_jsonb(NEW.cash_amount_minor)
  OR NEW.publisher_claims->'gross_amount_minor' IS DISTINCT FROM to_jsonb(NEW.gross_amount_minor)
  OR jsonb_typeof(NEW.publisher_claims->'transfers') IS DISTINCT FROM 'array' OR jsonb_typeof(NEW.publisher_claims->'deductions') IS DISTINCT FROM 'array'
  OR NOT COALESCE(pg_input_is_valid(NEW.publisher_claims->>'finalized_at','timestamptz'),false)
  OR (SELECT count(*) FROM jsonb_object_keys(NEW.account_claims))<>10
  OR NEW.account_claims->'scope' IS DISTINCT FROM NEW.publisher_claims->'scope'
  OR NEW.account_claims->>'authority_id' IS DISTINCT FROM NEW.account_authority_id OR NEW.account_claims->>'reference' IS DISTINCT FROM NEW.account_reference
  OR NEW.account_claims->>'publisher_authority_id' IS DISTINCT FROM NEW.publisher_authority_id
  OR NEW.account_claims->>'publisher_remittance_reference' IS DISTINCT FROM NEW.publisher_reference
  OR NEW.account_claims->>'publisher_evidence_sha256' IS DISTINCT FROM NEW.publisher_evidence_sha256
  OR NEW.account_claims->>'currency' IS DISTINCT FROM NEW.currency OR NEW.account_claims->'amount_minor' IS DISTINCT FROM to_jsonb(NEW.cash_amount_minor)
  OR jsonb_typeof(NEW.account_claims->'credits') IS DISTINCT FROM 'array'
  OR NOT COALESCE(pg_input_is_valid(NEW.account_claims->>'finalized_at','timestamptz'),false)
 THEN RAISE check_violation USING MESSAGE='split settlement requires exact complete publisher and independent credit evidence';END IF;
 IF regexp_replace(NEW.publisher_claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM NEW.publisher_finalized_at
  OR regexp_replace(NEW.account_claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM NEW.account_finalized_at
  OR NOT COALESCE(NEW.publisher_finalized_at<=NEW.account_finalized_at AND NEW.account_finalized_at<=NEW.recorded_at,false)
  OR jsonb_array_length(NEW.publisher_claims->'transfers') NOT BETWEEN 2 AND 50
  OR jsonb_array_length(NEW.publisher_claims->'deductions') NOT BETWEEN 0 AND 50
  OR jsonb_array_length(NEW.account_claims->'credits')<>jsonb_array_length(NEW.publisher_claims->'transfers')
 THEN RAISE check_violation USING MESSAGE='invalid split settlement finality or bounded inventory';END IF;
 refs:=ARRAY[NEW.publisher_reference];bank_refs:=ARRAY[NEW.account_reference];
 SELECT refs||COALESCE(array_agg(d->>'original_remittance_reference'),ARRAY[]::text[]) INTO refs FROM jsonb_array_elements(NEW.publisher_claims->'deductions') d;
 remaining:=NEW.cash_amount_minor;
 FOR transfer IN SELECT value FROM jsonb_array_elements(NEW.publisher_claims->'transfers') ORDER BY value->>'reference' COLLATE "C" LOOP
  IF jsonb_typeof(transfer) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(transfer))<>3
   OR jsonb_typeof(transfer->'reference') IS DISTINCT FROM 'string' OR COALESCE(transfer->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
   OR transfer->>'reference'=ANY(refs) OR jsonb_typeof(transfer->'amount_minor') IS DISTINCT FROM 'number'
   OR COALESCE(transfer->>'amount_minor','') !~ '^[1-9][0-9]*$' OR (transfer->>'amount_minor')::numeric>remaining
   OR NOT COALESCE(pg_input_is_valid(transfer->>'issued_at','timestamptz'),false)
  THEN RAISE check_violation USING MESSAGE='invalid exact issued split transfer';END IF;
  issued:=regexp_replace(transfer->>'issued_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
  SELECT value INTO credit FROM jsonb_array_elements(NEW.account_claims->'credits') WHERE value->>'transfer_reference'=transfer->>'reference';
  IF NOT FOUND OR (SELECT count(*) FROM jsonb_array_elements(NEW.account_claims->'credits') c WHERE c->>'transfer_reference'=transfer->>'reference')<>1
   OR jsonb_typeof(credit) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(credit))<>4
   OR jsonb_typeof(credit->'transfer_reference') IS DISTINCT FROM 'string' OR jsonb_typeof(credit->'bank_movement_reference') IS DISTINCT FROM 'string'
   OR COALESCE(credit->>'bank_movement_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' OR credit->>'bank_movement_reference'=ANY(bank_refs)
   OR credit->'amount_minor' IS DISTINCT FROM transfer->'amount_minor' OR NOT COALESCE(pg_input_is_valid(credit->>'settled_at','timestamptz'),false)
  THEN RAISE check_violation USING MESSAGE='each split transfer must match one distinct settled bank credit';END IF;
  effective:=regexp_replace(credit->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
  IF NOT COALESCE(isfinite(issued) AND isfinite(effective) AND issued<=NEW.publisher_finalized_at AND issued<=effective AND effective<=NEW.account_finalized_at,false)
  THEN RAISE check_violation USING MESSAGE='split bank credit cannot precede issuance or exceed confirmation finality';END IF;
  refs:=refs||ARRAY[transfer->>'reference'];bank_refs:=bank_refs||ARRAY[credit->>'bank_movement_reference'];remaining:=remaining-(transfer->>'amount_minor')::numeric;
 END LOOP;
 IF remaining<>0 THEN RAISE check_violation USING MESSAGE='split bank credits must conserve the entire actual cash amount';END IF;
 remaining:=NEW.gross_amount_minor-NEW.cash_amount_minor;
 FOR deduction IN SELECT value FROM jsonb_array_elements(NEW.publisher_claims->'deductions') ORDER BY value->>'reference' COLLATE "C" LOOP
  IF jsonb_typeof(deduction) IS DISTINCT FROM 'object' OR (SELECT count(*) FROM jsonb_object_keys(deduction))<>4
   OR jsonb_typeof(deduction->'original_remittance_reference') IS DISTINCT FROM 'string'
   OR COALESCE(deduction->>'original_remittance_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' OR deduction->>'original_remittance_reference'=NEW.publisher_reference
   OR jsonb_typeof(deduction->'reference') IS DISTINCT FROM 'string' OR COALESCE(deduction->>'reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' OR deduction->>'reference'=ANY(refs)
   OR jsonb_typeof(deduction->'amount_minor') IS DISTINCT FROM 'number' OR COALESCE(deduction->>'amount_minor','') !~ '^[1-9][0-9]*$'
   OR (deduction->>'amount_minor')::numeric>remaining OR NOT COALESCE(pg_input_is_valid(deduction->>'finalized_at','timestamptz'),false)
  THEN RAISE check_violation USING MESSAGE='invalid exact split-settlement recovery';END IF;
  effective:=regexp_replace(deduction->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz;
  SELECT * INTO original FROM configuration.advertising_accounting_receipts r WHERE r.publisher_authority_id=NEW.publisher_authority_id AND r.publisher_reference=deduction->>'original_remittance_reference';
  IF NOT FOUND OR original.change_id=NEW.change_id OR (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.account_authority_id)
   IS DISTINCT FROM (NEW.tenant_id,NEW.country_code,NEW.provider,NEW.publisher_id,NEW.settlement_account_id,NEW.currency,NEW.account_authority_id)
   OR NOT COALESCE(isfinite(effective) AND effective BETWEEN original.publisher_finalized_at AND NEW.publisher_finalized_at AND original.account_finalized_at<=NEW.account_finalized_at AND original.recorded_at<=NEW.recorded_at,false)
  THEN RAISE check_violation USING MESSAGE='split recovery must match its exact original scoped settlement';END IF;
  refs:=refs||ARRAY[deduction->>'reference'];remaining:=remaining-(deduction->>'amount_minor')::numeric;
 END LOOP;
 IF remaining<>0 THEN RAISE check_violation USING MESSAGE='split gross earnings must equal actual cash plus exact corrections';END IF;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_split_credit_settlement() FROM PUBLIC;

CREATE FUNCTION configuration.publish_advertising_split_credit_settlement()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE deduction jsonb; original_id text;
BEGIN
 INSERT INTO configuration.advertising_cash_change_claims(change_id,unadjusted_minor) VALUES(NEW.change_id,NEW.gross_amount_minor);
 INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
 SELECT authority_id,reference FROM (
  SELECT NEW.publisher_authority_id AS authority_id,NEW.publisher_reference AS reference
  UNION ALL SELECT NEW.account_authority_id,NEW.account_reference
  UNION ALL SELECT NEW.publisher_authority_id,t->>'reference' FROM jsonb_array_elements(NEW.publisher_claims->'transfers') t
  UNION ALL SELECT NEW.account_authority_id,c->>'bank_movement_reference' FROM jsonb_array_elements(NEW.account_claims->'credits') c
  UNION ALL SELECT NEW.publisher_authority_id,d->>'reference' FROM jsonb_array_elements(NEW.publisher_claims->'deductions') d
 ) sources ORDER BY authority_id COLLATE "C",reference COLLATE "C";
 INSERT INTO configuration.advertising_split_bank_credits(settlement_change_id,transfer_reference,bank_authority_id,bank_movement_reference,amount_minor,settled_at)
 SELECT NEW.change_id,c->>'transfer_reference',NEW.account_authority_id,c->>'bank_movement_reference',(c->>'amount_minor')::bigint,
  regexp_replace(c->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz FROM jsonb_array_elements(NEW.account_claims->'credits') c;
 FOR deduction IN SELECT value FROM jsonb_array_elements(NEW.publisher_claims->'deductions') ORDER BY value->>'reference' COLLATE "C" LOOP
  SELECT change_id INTO original_id FROM configuration.advertising_accounting_receipts WHERE publisher_authority_id=NEW.publisher_authority_id AND publisher_reference=deduction->>'original_remittance_reference';
  UPDATE configuration.advertising_cash_change_claims SET unadjusted_minor=unadjusted_minor-(deduction->>'amount_minor')::bigint
   WHERE change_id=original_id AND unadjusted_minor>=(deduction->>'amount_minor')::bigint;
  IF NOT FOUND THEN RAISE check_violation USING MESSAGE='split recoveries exceed remaining original earnings';END IF;
  INSERT INTO configuration.advertising_split_credit_recoveries(settlement_change_id,original_change_id,reference,amount_minor,finalized_at)
  VALUES(NEW.change_id,original_id,deduction->>'reference',(deduction->>'amount_minor')::bigint,regexp_replace(deduction->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz);
 END LOOP;
 RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.publish_advertising_split_credit_settlement() FROM PUBLIC;
CREATE TRIGGER advertising_split_credit_validate BEFORE INSERT ON configuration.advertising_split_credit_settlements FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_split_credit_settlement();
CREATE TRIGGER advertising_split_credit_publish AFTER INSERT ON configuration.advertising_split_credit_settlements FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_split_credit_settlement();
CREATE TRIGGER advertising_split_credit_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_split_credit_settlements FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_credit_no_truncate BEFORE TRUNCATE ON configuration.advertising_split_credit_settlements FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_bank_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_split_bank_credits FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_bank_no_truncate BEFORE TRUNCATE ON configuration.advertising_split_bank_credits FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_recovery_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_split_credit_recoveries FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_recovery_no_truncate BEFORE TRUNCATE ON configuration.advertising_split_credit_recoveries FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
REVOKE ALL ON configuration.advertising_split_credit_settlements,configuration.advertising_split_bank_credits,configuration.advertising_split_credit_recoveries FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_split_credit_settlements TO planext4u_admin_runtime;
GRANT SELECT ON configuration.advertising_split_bank_credits,configuration.advertising_split_credit_recoveries TO planext4u_admin_runtime;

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
FROM configuration.advertising_zero_cash_settlements z
UNION ALL
SELECT s.change_id,'SPLIT_CREDIT_SETTLEMENT',s.tenant_id,s.country_code,s.provider,s.publisher_id,s.settlement_account_id,s.currency,
 s.publisher_authority_id,s.publisher_reference,s.publisher_evidence_sha256,s.publisher_finalized_at,
 s.account_authority_id,s.account_reference,s.account_evidence_sha256,s.account_finalized_at,s.cash_amount_minor,s.gross_amount_minor,s.recorded_at
FROM configuration.advertising_split_credit_settlements s;
CREATE OR REPLACE VIEW configuration.advertising_accounting_recoveries AS
SELECT d.netting_change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,d.original_change_id,d.reference,d.amount_minor,d.finalized_at
FROM configuration.advertising_cash_netting_deductions d
UNION ALL
SELECT settlement_change_id,settlement_kind,original_change_id,reference,amount_minor,finalized_at FROM configuration.advertising_zero_cash_recoveries
UNION ALL SELECT settlement_change_id,'SPLIT_CREDIT_SETTLEMENT',original_change_id,reference,amount_minor,finalized_at
FROM configuration.advertising_split_credit_recoveries;
CREATE OR REPLACE VIEW configuration.advertising_recovery_headers AS
SELECT n.change_id AS settlement_change_id,'CASH_NETTING'::text AS settlement_kind,n.evidence_sha256,n.claims
FROM configuration.advertising_cash_nettings n
UNION ALL
SELECT z.change_id,'ZERO_CASH_SETTLEMENT',z.publisher_evidence_sha256,z.publisher_claims FROM configuration.advertising_zero_cash_settlements z
UNION ALL SELECT change_id,'SPLIT_CREDIT_SETTLEMENT',publisher_evidence_sha256,publisher_claims FROM configuration.advertising_split_credit_settlements;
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
 WHERE incoming.change_id=NEW.change_id AND r.receipt_kind IN('ZERO_CASH_SETTLEMENT','SPLIT_CREDIT_SETTLEMENT');
 RETURN NULL;
END $$;
CREATE OR REPLACE FUNCTION configuration.advertising_recovery_facts_before_split(p_tenant uuid,p_country text,p_receipt text)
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
REVOKE ALL ON FUNCTION configuration.advertising_recovery_facts_before_split(uuid,text,text) FROM PUBLIC;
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
CREATE OR REPLACE FUNCTION configuration.fence_advertising_geographic_cash()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    IF TG_TABLE_NAME='advertising_cash_receipts' THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id) VALUES(NEW.change_id);
    ELSIF TG_TABLE_NAME IN('advertising_zero_cash_settlements','advertising_split_credit_settlements') THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id,source_id,registered_at) VALUES(NEW.change_id,NEW.source_id,NEW.recorded_at);
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER advertising_split_credit_geographic_fence AFTER INSERT ON configuration.advertising_split_credit_settlements FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();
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
RESET ROLE;
