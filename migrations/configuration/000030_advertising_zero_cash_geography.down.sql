SET ROLE planext4u_configuration_owner;
SELECT pg_advisory_xact_lock(hashtextextended('advertising-netting-geography-v1',0));
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_nettings,
 configuration.advertising_zero_cash_settlements,configuration.advertising_zero_cash_recoveries,configuration.advertising_geographic_allocations IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
 IF EXISTS(SELECT FROM configuration.advertising_geographic_allocations WHERE claims?'zero_cash_original' OR claims?'zero_cash_recoveries') THEN
  RAISE check_violation USING MESSAGE='geographic non-cash history requires roll-forward repair';
 END IF;
END $$;
DROP TRIGGER advertising_zero_cash_geographic_fence ON configuration.advertising_zero_cash_settlements;
CREATE OR REPLACE FUNCTION configuration.fence_advertising_geographic_cash()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    IF TG_TABLE_NAME='advertising_cash_receipts' THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id) VALUES(NEW.change_id);
    END IF;
    RETURN NEW;
END $$;
CREATE OR REPLACE FUNCTION configuration.validate_advertising_geographic_allocation()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    original configuration.advertising_cash_receipts%ROWTYPE;
    head configuration.advertising_geographic_heads%ROWTYPE;
    remaining bigint;
    expected_adjustments jsonb;
    latest_effective timestamptz;
    expected_netting jsonb;
    latest_netting_us bigint;
    total numeric;
    line_count bigint;
    distinct_count bigint;
BEGIN
    NEW.recorded_at:=clock_timestamp();
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    PERFORM 1 FROM configuration.advertising_geographic_roots WHERE original_change_id=NEW.original_change_id FOR UPDATE;
    SELECT * INTO original FROM configuration.advertising_cash_receipts WHERE change_id=NEW.original_change_id;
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
    latest_effective:=greatest(original.remittance_finalized_at,original.bank_settled_at,latest_effective);
    expected_netting:=configuration.advertising_cash_netting_facts(NEW.tenant_id,NEW.country_code,NEW.original_change_id);
    IF expected_netting IS NOT NULL THEN
        SELECT max(greatest((r->>'deposit_finalized_at_us')::bigint,(r->>'deposit_settled_at_us')::bigint))
        INTO latest_netting_us FROM jsonb_array_elements(COALESCE(expected_netting->'incoming','[]'::jsonb)||COALESCE(expected_netting->'outgoing','[]'::jsonb)) r;
        latest_effective:=greatest(latest_effective,timestamptz 'epoch'+latest_netting_us*interval '1 microsecond');
    END IF;
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>(CASE WHEN expected_netting IS NULL THEN 11 ELSE 12 END)
        OR NEW.claims->'netting' IS DISTINCT FROM expected_netting OR octet_length(NEW.claims::text)>16777216
        OR NEW.authority_id IN(original.remittance_authority_id,original.bank_authority_id)
        OR NEW.claims->>'authority_id' IS DISTINCT FROM NEW.authority_id
        OR NEW.claims->>'reference' IS DISTINCT FROM NEW.reference
        OR NEW.claims->>'basis' IS DISTINCT FROM 'VERIFIED_GEOGRAPHIC_REVENUE'
        OR COALESCE(NEW.claims->>'basis_reference','') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
        OR NEW.claims->>'currency' IS DISTINCT FROM original.currency
        OR NEW.claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',original.tenant_id::text,'country_code',original.country_code,
            'provider',original.provider,'publisher_id',original.publisher_id,'settlement_account_id',original.settlement_account_id)
        OR NEW.claims->'original' IS DISTINCT FROM jsonb_build_object('remittance_authority_id',original.remittance_authority_id,
            'remittance_reference',original.remittance_reference,'bank_authority_id',original.bank_authority_id,
            'bank_movement_reference',original.bank_movement_reference,'amount_minor',original.amount_minor)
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
CREATE OR REPLACE FUNCTION configuration.advertising_cash_netting_facts(p_tenant uuid,p_country text,p_receipt text)
RETURNS jsonb LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    original configuration.advertising_cash_receipts%ROWTYPE;
    relevant text[];
    incoming jsonb;
    outgoing jsonb;
    unsupported jsonb:='{"unsupported":true}';
BEGIN
    SELECT * INTO original FROM configuration.advertising_cash_receipts
        WHERE change_id=p_receipt AND tenant_id=p_tenant AND country_code=p_country;
    IF NOT FOUND THEN RETURN unsupported; END IF;
    SELECT array_agg(change_id) INTO relevant FROM (
        SELECT n.change_id FROM configuration.advertising_cash_nettings n
        WHERE n.change_id=p_receipt
          OR n.change_id IN(SELECT d.netting_change_id FROM configuration.advertising_cash_netting_deductions d WHERE d.original_change_id=p_receipt)
          OR n.claims @> jsonb_build_object('scope',jsonb_build_object('tenant_id',p_tenant::text,'country_code',p_country,
                'provider',original.provider,'publisher_id',original.publisher_id,'settlement_account_id',original.settlement_account_id),
                'deductions',jsonb_build_array(jsonb_build_object('original_remittance_reference',original.remittance_reference)))
        ORDER BY n.change_id LIMIT 10002
    ) x;
    IF relevant IS NULL THEN
        IF original.netting_evidence_sha256 IS NOT NULL THEN RETURN unsupported; END IF;
        RETURN NULL;
    END IF;
    IF p_country<>'IN' OR original.currency<>'INR' OR cardinality(relevant)>10001 THEN RETURN unsupported; END IF;
    -- Validate both immutable representations before allowing money recognition.
    -- Discover outgoing receipts through signed claims too: a missing lineage
    -- row must invalidate a proof rather than silently remove a correction.
    IF EXISTS(
        SELECT FROM configuration.advertising_cash_nettings n
        JOIN configuration.advertising_cash_receipts c ON c.change_id=n.change_id
        WHERE n.change_id=ANY(relevant) AND (
          (c.tenant_id,c.country_code,c.provider,c.publisher_id,c.settlement_account_id,c.currency,c.remittance_authority_id,c.bank_authority_id)
          IS DISTINCT FROM (original.tenant_id,original.country_code,original.provider,original.publisher_id,original.settlement_account_id,original.currency,original.remittance_authority_id,original.bank_authority_id)
          OR c.netting_evidence_sha256 IS DISTINCT FROM n.evidence_sha256 OR c.remittance_evidence_sha256<>n.evidence_sha256
          OR n.claims->'amount_minor' IS DISTINCT FROM to_jsonb(c.amount_minor)
          OR n.claims->>'reference' IS DISTINCT FROM c.remittance_reference
          OR n.claims->>'authority_id' IS DISTINCT FROM c.remittance_authority_id
          OR n.claims->>'currency' IS DISTINCT FROM c.currency
          OR c.remittance_finalized_at IS DISTINCT FROM regexp_replace(n.claims->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
          OR n.claims->'scope' IS DISTINCT FROM jsonb_build_object('tenant_id',c.tenant_id::text,'country_code',c.country_code,
                'provider',c.provider,'publisher_id',c.publisher_id,'settlement_account_id',c.settlement_account_id)
          OR (SELECT count(*) FROM configuration.advertising_cash_netting_deductions d WHERE d.netting_change_id=n.change_id)
                <>jsonb_array_length(n.claims->'deductions')
          OR (n.claims->>'gross_amount_minor')::numeric<>c.amount_minor+(SELECT sum((d->>'amount_minor')::numeric) FROM jsonb_array_elements(n.claims->'deductions') d)
          OR EXISTS(
            SELECT FROM jsonb_array_elements(n.claims->'deductions') raw
            LEFT JOIN configuration.advertising_cash_receipts o ON o.remittance_authority_id=c.remittance_authority_id
                AND o.remittance_reference=raw->>'original_remittance_reference'
            LEFT JOIN configuration.advertising_cash_netting_deductions d ON d.netting_change_id=n.change_id AND d.reference=raw->>'reference'
            WHERE o.change_id IS NULL OR d.original_change_id IS DISTINCT FROM o.change_id
              OR d.amount_minor IS DISTINCT FROM (raw->>'amount_minor')::bigint
              OR d.finalized_at IS DISTINCT FROM regexp_replace(raw->>'finalized_at','(\.[0-9]{6})[0-9]+','\1')::timestamptz
              OR (o.tenant_id,o.country_code,o.provider,o.publisher_id,o.settlement_account_id,o.currency,o.bank_authority_id)
                 IS DISTINCT FROM (c.tenant_id,c.country_code,c.provider,c.publisher_id,c.settlement_account_id,c.currency,c.bank_authority_id)
              OR NOT EXISTS(SELECT FROM configuration.advertising_cash_source_claims used WHERE used.authority_id=c.remittance_authority_id AND used.reference=d.reference)
          )
        )
    ) THEN RETURN unsupported; END IF;
    SELECT COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE netting_change_id=p_receipt),'[]'::jsonb),
           COALESCE(jsonb_agg(facts ORDER BY reference COLLATE "C") FILTER(WHERE original_change_id=p_receipt),'[]'::jsonb)
    INTO incoming,outgoing FROM (
        SELECT d.netting_change_id,d.original_change_id,d.reference,jsonb_build_object(
            'deposit',jsonb_build_object('remittance_authority_id',c.remittance_authority_id,'remittance_reference',c.remittance_reference,
                'bank_authority_id',c.bank_authority_id,'bank_movement_reference',c.bank_movement_reference,'amount_minor',c.amount_minor),
            'remittance_evidence_sha256',c.remittance_evidence_sha256,'bank_evidence_sha256',c.bank_evidence_sha256,
            'original_remittance_reference',o.remittance_reference,'reference',d.reference,'amount_minor',d.amount_minor,
            'finalized_at_us',(extract(epoch FROM d.finalized_at)*1000000)::bigint,
            'deposit_finalized_at_us',(extract(epoch FROM c.remittance_finalized_at)*1000000)::bigint,
            'deposit_settled_at_us',(extract(epoch FROM c.bank_settled_at)*1000000)::bigint) AS facts
        FROM configuration.advertising_cash_netting_deductions d
        JOIN configuration.advertising_cash_receipts c ON c.change_id=d.netting_change_id
        JOIN configuration.advertising_cash_receipts o ON o.change_id=d.original_change_id
        WHERE d.netting_change_id=ANY(relevant) AND (d.netting_change_id=p_receipt OR d.original_change_id=p_receipt)
    ) x;
    IF jsonb_array_length(incoming)>50 OR jsonb_array_length(outgoing)>10000
        OR jsonb_array_length(incoming)+jsonb_array_length(outgoing)=0 THEN RETURN unsupported; END IF;
    RETURN jsonb_build_object('incoming',incoming,'outgoing',outgoing);
END $$;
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

DELETE FROM configuration.advertising_geographic_roots r USING configuration.advertising_zero_cash_settlements z WHERE r.original_change_id=z.change_id;
ALTER TABLE configuration.advertising_geographic_roots DROP CONSTRAINT advertising_geographic_roots_original_change_id_fkey;
ALTER TABLE configuration.advertising_geographic_roots ADD CONSTRAINT advertising_geographic_roots_original_change_id_fkey FOREIGN KEY(original_change_id) REFERENCES configuration.advertising_cash_receipts(change_id);
DROP VIEW configuration.advertising_recovery_headers;
DROP VIEW configuration.advertising_accounting_recoveries;
DROP FUNCTION configuration.advertising_recovery_facts(uuid,text,text);
DROP FUNCTION configuration.advertising_zero_cash_source(text);
RESET ROLE;
