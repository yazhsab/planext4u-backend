SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_split_credit_settlements,configuration.advertising_split_bank_credits,
 configuration.advertising_cash_change_claims,configuration.advertising_geographic_allocations IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE configuration.advertising_split_credit_adjustments (
 LIKE configuration.advertising_cash_receipts INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_split_credit_settlements(change_id),
 original_transfer_reference text COLLATE "C" NOT NULL,
 original_bank_movement_reference text COLLATE "C" NOT NULL,
 publisher_claims jsonb NOT NULL CHECK(jsonb_typeof(publisher_claims)='object' AND octet_length(publisher_claims::text)<=65536),
 bank_claims jsonb NOT NULL CHECK(jsonb_typeof(bank_claims)='object' AND octet_length(bank_claims::text)<=65536),
 PRIMARY KEY(change_id),CHECK(change_id ~ '^change-[a-f0-9]{64}$'),CHECK(country_code='IN' AND currency='INR'),
 CHECK(amount_minor<=9007199254740991),CHECK(change_id<>original_change_id),
 FOREIGN KEY(original_change_id,original_transfer_reference) REFERENCES configuration.advertising_split_bank_credits(settlement_change_id,transfer_reference)
);
CREATE INDEX advertising_split_debit_scope ON configuration.advertising_split_credit_adjustments(tenant_id,country_code,original_change_id,recorded_at DESC,change_id DESC);
CREATE TABLE configuration.advertising_split_credit_debit_claims (
 change_id text COLLATE "C" PRIMARY KEY REFERENCES configuration.advertising_cash_change_claims(change_id) DEFERRABLE INITIALLY DEFERRED,
 original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_split_credit_settlements(change_id),
 original_transfer_reference text COLLATE "C" NOT NULL,
 amount_minor bigint NOT NULL CHECK(amount_minor BETWEEN 1 AND 9007199254740991),
 FOREIGN KEY(original_change_id,original_transfer_reference) REFERENCES configuration.advertising_split_bank_credits(settlement_change_id,transfer_reference)
);
CREATE INDEX advertising_split_debit_credit_capacity ON configuration.advertising_split_credit_debit_claims(original_change_id,original_transfer_reference);
COMMENT ON TABLE configuration.advertising_split_credit_debit_claims IS 'Owner-only durable lineage and per-credit physical debit capacity; missing public headers cannot silently restore earnings.';
REVOKE ALL ON configuration.advertising_split_credit_adjustments,configuration.advertising_split_credit_debit_claims FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_split_credit_adjustments TO planext4u_admin_runtime;

CREATE FUNCTION configuration.advertising_split_debit_claims_sha256(p jsonb,p_bank boolean)
RETURNS text LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to('p4u-advertising-cash-evidence-v1'||chr(10)||
 CASE WHEN p_bank THEN 'SETTLED_DEBIT' ELSE 'FINAL_NEGATIVE_ADJUSTMENT' END||chr(10)||
 replace(replace(replace((CASE WHEN p_bank THEN json_build_object(
  'scope',json_build_object('tenant_id',p#>>'{scope,tenant_id}','country_code',p#>>'{scope,country_code}','provider',p#>>'{scope,provider}','publisher_id',p#>>'{scope,publisher_id}','settlement_account_id',p#>>'{scope,settlement_account_id}'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor',
  'remittance_authority_id',p->>'remittance_authority_id','remittance_reference',p->>'remittance_reference','settled_at',p->>'settled_at','original_bank_movement_reference',p->>'original_bank_movement_reference')
 ELSE json_build_object(
  'scope',json_build_object('tenant_id',p#>>'{scope,tenant_id}','country_code',p#>>'{scope,country_code}','provider',p#>>'{scope,provider}','publisher_id',p#>>'{scope,publisher_id}','settlement_account_id',p#>>'{scope,settlement_account_id}'),
  'authority_id',p->>'authority_id','reference',p->>'reference','currency',p->>'currency','amount_minor',p->'amount_minor','finalized_at',p->>'finalized_at','original_remittance_reference',p->>'original_remittance_reference') END)::text,', ',','),' :',':'),': ',':'),'UTF8')),'hex');
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_debit_claims_sha256(jsonb,boolean) FROM PUBLIC;

-- Canonical UTC strings retain all nine fractional digits even though ledger
-- metadata is stored at PostgreSQL microsecond precision.
CREATE FUNCTION configuration.advertising_split_debit_utc_nanos(p text)
RETURNS numeric LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog SET TimeZone='UTC' AS $$
 SELECT extract(epoch FROM regexp_replace(p,'(\.[0-9]{6})[0-9]+','\1')::timestamptz)*1000000000
  + COALESCE((rpad(substring(p FROM '\.([0-9]+)Z$'),9,'0')::bigint%1000),0);
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_debit_utc_nanos(text) FROM PUBLIC;

CREATE FUNCTION configuration.advertising_split_credit_debits_ready()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT configuration.advertising_split_credit_geography_ready()
 AND has_table_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_adjustments','SELECT')
 AND has_table_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_adjustments','INSERT')
 AND NOT has_table_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_adjustments','UPDATE,DELETE,TRUNCATE,TRIGGER')
 AND NOT has_any_column_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_adjustments','UPDATE')
 AND NOT has_any_column_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_debit_claims','SELECT,INSERT,UPDATE,REFERENCES')
 AND NOT has_table_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_debit_claims','DELETE,TRUNCATE,TRIGGER,MAINTAIN')
 AND (SELECT count(*)=7 FROM pg_trigger WHERE NOT tgisinternal AND tgenabled IN('O','A') AND (
  tgrelid='configuration.advertising_split_credit_adjustments'::regclass AND (
   tgname='advertising_split_debit_validate' AND tgtype=7 AND tgfoid=to_regprocedure('configuration.validate_advertising_split_credit_debit()') OR
   tgname='advertising_split_debit_publish' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.publish_advertising_split_credit_debit()') OR
   tgname='advertising_split_debit_geographic_fence' AND tgtype=5 AND tgfoid=to_regprocedure('configuration.fence_advertising_geographic_cash()') OR
   tgname='advertising_split_debit_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_debit_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()')) OR
  tgrelid='configuration.advertising_split_credit_debit_claims'::regclass AND (
   tgname='advertising_split_debit_claims_immutable' AND tgtype=27 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()') OR
   tgname='advertising_split_debit_claims_no_truncate' AND tgtype=34 AND tgfoid=to_regprocedure('configuration.advertising_evidence_immutable()'))))
 AND (SELECT count(*)=8 FROM pg_proc p WHERE p.pronamespace='configuration'::regnamespace
  AND p.proname IN('advertising_split_debit_utc_nanos','advertising_split_debit_claims_sha256','advertising_split_credit_debits_ready','advertising_split_credit_debit_fields_valid','advertising_split_credit_debit_history_valid','advertising_split_credit_debit_facts','validate_advertising_split_credit_debit','publish_advertising_split_credit_debit')
  AND pg_get_userbyid(p.proowner)='planext4u_configuration_owner' AND 'search_path=pg_catalog'=ANY(p.proconfig)
  AND p.prosecdef=(p.proname NOT IN('advertising_split_debit_claims_sha256','advertising_split_debit_utc_nanos')))
 AND has_function_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_debits_ready()','EXECUTE')
 AND has_function_privilege('planext4u_admin_runtime','configuration.advertising_split_credit_debit_facts(uuid,text,text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_transaction_runtime','configuration.advertising_split_credit_debit_facts(uuid,text,text)','EXECUTE')
 AND NOT has_function_privilege('planext4u_fulfillment_runtime','configuration.advertising_split_credit_debit_facts(uuid,text,text)','EXECUTE');
$$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_debits_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_split_credit_debits_ready() TO planext4u_admin_runtime;

CREATE FUNCTION configuration.advertising_split_credit_debit_fields_valid(s configuration.advertising_split_credit_adjustments)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE original configuration.advertising_split_credit_settlements%ROWTYPE; credit configuration.advertising_split_bank_credits%ROWTYPE;
 p jsonb:=s.publisher_claims;b jsonb:=s.bank_claims;scope jsonb;
 utc_time text:='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{0,8}[1-9])?Z$';
BEGIN
 SELECT * INTO original FROM configuration.advertising_split_credit_settlements WHERE change_id=s.original_change_id;
 IF NOT FOUND OR NOT configuration.advertising_split_credit_evidence_valid(original.change_id) OR NOT configuration.advertising_split_credit_debits_ready() THEN RETURN false;END IF;
 SELECT * INTO credit FROM configuration.advertising_split_bank_credits WHERE settlement_change_id=s.original_change_id AND transfer_reference=s.original_transfer_reference;
 IF NOT FOUND OR (s.tenant_id,s.country_code,s.provider,s.publisher_id,s.settlement_account_id,s.currency,s.remittance_authority_id,s.bank_authority_id)
  IS DISTINCT FROM(original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.publisher_authority_id,original.account_authority_id)
  OR s.original_bank_movement_reference IS DISTINCT FROM credit.bank_movement_reference OR s.bank_authority_id<>credit.bank_authority_id
  OR s.amount_minor NOT BETWEEN 1 AND credit.amount_minor OR s.change_id=s.original_change_id
  OR NOT COALESCE(isfinite(s.recorded_at) AND s.recorded_at>=original.recorded_at AND s.remittance_finalized_at BETWEEN original.publisher_finalized_at AND s.recorded_at
   AND s.bank_settled_at BETWEEN credit.settled_at AND s.recorded_at,false)
 THEN RETURN false;END IF;
 scope:=jsonb_build_object('tenant_id',s.tenant_id::text,'country_code',s.country_code,'provider',s.provider,'publisher_id',s.publisher_id,'settlement_account_id',s.settlement_account_id);
 IF p-'finalized_at' IS DISTINCT FROM jsonb_build_object('scope',scope,'authority_id',s.remittance_authority_id,'reference',s.remittance_reference,'currency',s.currency,'amount_minor',s.amount_minor,'original_remittance_reference',original.publisher_reference)
  OR b-'settled_at' IS DISTINCT FROM jsonb_build_object('scope',scope,'authority_id',s.bank_authority_id,'reference',s.bank_movement_reference,'currency',s.currency,'amount_minor',s.amount_minor,
   'remittance_authority_id',s.remittance_authority_id,'remittance_reference',s.remittance_reference,'original_bank_movement_reference',credit.bank_movement_reference)
  OR s.remittance_reference=ANY(ARRAY[original.publisher_reference,credit.transfer_reference])
  OR s.bank_movement_reference=ANY(ARRAY[original.account_reference,credit.bank_movement_reference])
  OR COALESCE(p->>'finalized_at','') !~ utc_time OR COALESCE(b->>'settled_at','') !~ utc_time
  OR NOT COALESCE(pg_input_is_valid(p->>'finalized_at','timestamptz') AND pg_input_is_valid(b->>'settled_at','timestamptz'),false)
 THEN RETURN false;END IF;
 IF regexp_replace(p->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM s.remittance_finalized_at
  OR regexp_replace(b->>'settled_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz IS DISTINCT FROM s.bank_settled_at
  OR configuration.advertising_split_debit_utc_nanos(p->>'finalized_at')<configuration.advertising_split_debit_utc_nanos(original.publisher_claims->>'finalized_at')
  OR configuration.advertising_split_debit_utc_nanos(b->>'settled_at')<(SELECT configuration.advertising_split_debit_utc_nanos(c->>'settled_at') FROM jsonb_array_elements(original.account_claims->'credits') c WHERE c->>'transfer_reference'=s.original_transfer_reference)
  OR configuration.advertising_split_debit_claims_sha256(p,false) IS DISTINCT FROM s.remittance_evidence_sha256
  OR configuration.advertising_split_debit_claims_sha256(b,true) IS DISTINCT FROM s.bank_evidence_sha256
 THEN RETURN false;END IF;
 RETURN true;
EXCEPTION WHEN data_exception THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_debit_fields_valid(configuration.advertising_split_credit_adjustments) FROM PUBLIC;

CREATE FUNCTION configuration.advertising_split_credit_debit_history_valid(p_original text)
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE original configuration.advertising_split_credit_settlements%ROWTYPE; total numeric; remaining bigint;
BEGIN
 SELECT * INTO original FROM configuration.advertising_split_credit_settlements WHERE change_id=p_original;
 IF NOT FOUND OR NOT configuration.advertising_split_credit_debits_ready() OR NOT configuration.advertising_split_credit_evidence_valid(p_original) THEN RETURN false;END IF;
 IF EXISTS(SELECT FROM configuration.advertising_split_credit_debit_claims c LEFT JOIN configuration.advertising_split_credit_adjustments d ON d.change_id=c.change_id
  WHERE c.original_change_id=p_original AND (d.change_id IS NULL OR (d.original_change_id,d.original_transfer_reference,d.amount_minor) IS DISTINCT FROM(c.original_change_id,c.original_transfer_reference,c.amount_minor)))
  OR EXISTS(SELECT FROM configuration.advertising_split_credit_adjustments d LEFT JOIN configuration.advertising_split_credit_debit_claims c ON c.change_id=d.change_id
   WHERE d.original_change_id=p_original AND (c.change_id IS NULL OR c.original_change_id<>p_original OR NOT configuration.advertising_split_credit_debit_fields_valid(d)
    OR NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims q WHERE q.change_id=d.change_id AND q.unadjusted_minor IS NULL)
    OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=d.remittance_authority_id AND q.reference=d.remittance_reference)
    OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims q WHERE q.authority_id=d.bank_authority_id AND q.reference=d.bank_movement_reference)))
  OR EXISTS(SELECT FROM configuration.advertising_split_credit_debit_claims c LEFT JOIN configuration.advertising_split_bank_credits b
   ON b.settlement_change_id=c.original_change_id AND b.transfer_reference=c.original_transfer_reference WHERE c.original_change_id=p_original
   GROUP BY c.original_transfer_reference,b.amount_minor HAVING b.amount_minor IS NULL OR sum(c.amount_minor)::numeric>b.amount_minor)
 THEN RETURN false;END IF;
 SELECT COALESCE(sum(amount_minor),0) INTO total FROM configuration.advertising_split_credit_debit_claims WHERE original_change_id=p_original;
 SELECT unadjusted_minor INTO remaining FROM configuration.advertising_cash_change_claims WHERE change_id=p_original;
 RETURN remaining IS NOT NULL AND remaining::numeric=original.gross_amount_minor-total-COALESCE((SELECT sum(amount_minor) FROM configuration.advertising_accounting_recoveries WHERE original_change_id=p_original),0);
EXCEPTION WHEN data_exception THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_debit_history_valid(text) FROM PUBLIC;

CREATE FUNCTION configuration.advertising_split_credit_debit_facts(p_tenant uuid,p_country text,p_original text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE result jsonb;
BEGIN
 IF NOT EXISTS(SELECT FROM configuration.advertising_split_credit_settlements WHERE change_id=p_original AND tenant_id=p_tenant AND country_code=p_country) THEN RETURN NULL;END IF;
 IF NOT configuration.advertising_split_credit_debit_history_valid(p_original) OR (SELECT count(*) FROM configuration.advertising_split_credit_adjustments WHERE original_change_id=p_original)>10000
 THEN RETURN '{"unsupported":true}'::jsonb;END IF;
 SELECT jsonb_agg(jsonb_build_object('debit',jsonb_build_object('remittance_authority_id',d.remittance_authority_id,'remittance_reference',d.remittance_reference,
  'bank_authority_id',d.bank_authority_id,'bank_movement_reference',d.bank_movement_reference,'amount_minor',d.amount_minor),
  'original_transfer_reference',d.original_transfer_reference,'original_bank_movement_reference',d.original_bank_movement_reference,
  'publisher_evidence_sha256',d.remittance_evidence_sha256,'bank_evidence_sha256',d.bank_evidence_sha256,
  'publisher_finalized_at_us',(extract(epoch FROM d.remittance_finalized_at)*1000000)::bigint,'bank_settled_at_us',(extract(epoch FROM d.bank_settled_at)*1000000)::bigint)
  ORDER BY d.remittance_reference COLLATE "C") INTO result FROM configuration.advertising_split_credit_adjustments d WHERE d.original_change_id=p_original;
 RETURN result;
END $$;
REVOKE ALL ON FUNCTION configuration.advertising_split_credit_debit_facts(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION configuration.advertising_split_credit_debit_facts(uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION configuration.validate_advertising_split_credit_debit()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE amount bigint; available numeric;
BEGIN
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('advertising-netting-geography-v1',0));
 PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
 NEW.recorded_at:=clock_timestamp();
 IF NOT configuration.advertising_split_credit_debit_fields_valid(NEW) OR NOT configuration.advertising_split_credit_debit_history_valid(NEW.original_change_id)
 THEN RAISE check_violation USING MESSAGE='split debit requires complete exact scoped physical bank evidence';END IF;
 SELECT amount_minor INTO amount FROM configuration.advertising_split_bank_credits WHERE settlement_change_id=NEW.original_change_id AND transfer_reference=NEW.original_transfer_reference;
 SELECT amount-COALESCE(sum(amount_minor),0) INTO available FROM configuration.advertising_split_credit_debit_claims WHERE original_change_id=NEW.original_change_id AND original_transfer_reference=NEW.original_transfer_reference;
 IF NEW.amount_minor>available OR NOT EXISTS(SELECT FROM configuration.advertising_cash_change_claims WHERE change_id=NEW.original_change_id AND unadjusted_minor>=NEW.amount_minor)
 THEN RAISE check_violation USING MESSAGE='split debit exceeds the actual bank credit or remaining earnings';END IF;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.validate_advertising_split_credit_debit() FROM PUBLIC;

CREATE FUNCTION configuration.publish_advertising_split_credit_debit()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 INSERT INTO configuration.advertising_cash_change_claims(change_id) VALUES(NEW.change_id);
 INSERT INTO configuration.advertising_cash_source_claims(authority_id,reference)
 SELECT authority_id,reference FROM(VALUES(NEW.remittance_authority_id,NEW.remittance_reference),(NEW.bank_authority_id,NEW.bank_movement_reference))s(authority_id,reference)
 ORDER BY authority_id COLLATE "C",reference COLLATE "C";
 UPDATE configuration.advertising_cash_change_claims SET unadjusted_minor=unadjusted_minor-NEW.amount_minor WHERE change_id=NEW.original_change_id AND unadjusted_minor>=NEW.amount_minor;
 IF NOT FOUND THEN RAISE check_violation USING MESSAGE='split debit exceeds remaining original earnings';END IF;
 INSERT INTO configuration.advertising_split_credit_debit_claims(change_id,original_change_id,original_transfer_reference,amount_minor)
 VALUES(NEW.change_id,NEW.original_change_id,NEW.original_transfer_reference,NEW.amount_minor);
 RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.publish_advertising_split_credit_debit() FROM PUBLIC;

CREATE TRIGGER advertising_split_debit_validate BEFORE INSERT ON configuration.advertising_split_credit_adjustments FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_split_credit_debit();
CREATE TRIGGER advertising_split_debit_publish AFTER INSERT ON configuration.advertising_split_credit_adjustments FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_split_credit_debit();
CREATE TRIGGER advertising_split_debit_geographic_fence AFTER INSERT ON configuration.advertising_split_credit_adjustments FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();
CREATE TRIGGER advertising_split_debit_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_split_credit_adjustments FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_debit_no_truncate BEFORE TRUNCATE ON configuration.advertising_split_credit_adjustments FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_debit_claims_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_split_credit_debit_claims FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_split_debit_claims_no_truncate BEFORE TRUNCATE ON configuration.advertising_split_credit_debit_claims FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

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
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>(11+(CASE WHEN expected_netting IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_zero IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_split IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_original_split IS NULL THEN 0 ELSE 1 END)+(CASE WHEN expected_split_debits IS NULL THEN 0 ELSE 1 END))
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
 b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,a.claims,a.evidence_sha256,a.recorded_at,
 COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AND NOT (f.facts?'unsupported')
  AND a.claims->'netting' IS NOT DISTINCT FROM NULLIF(f.facts->'cash','null'::jsonb)
  AND a.claims->'zero_cash_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'zero','null'::jsonb)
  AND a.claims->'zero_cash_original' IS NOT DISTINCT FROM configuration.advertising_zero_cash_source(r.change_id)
  AND a.claims->'split_credit_original' IS NOT DISTINCT FROM split.split_original
  AND a.claims->'split_credit_recoveries' IS NOT DISTINCT FROM NULLIF(f.facts->'split','null'::jsonb)
  AND NOT COALESCE(d.facts?'unsupported',false)
  AND a.claims->'split_credit_debits' IS NOT DISTINCT FROM d.facts AS cash_current
FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id
LEFT JOIN LATERAL(SELECT configuration.advertising_recovery_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) f ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_split_credit_source(r.change_id) AS split_original OFFSET 0) split ON true
LEFT JOIN LATERAL(SELECT configuration.advertising_split_credit_debit_facts(r.tenant_id,r.country_code,r.change_id) AS facts OFFSET 0) d ON true;
RESET ROLE;
