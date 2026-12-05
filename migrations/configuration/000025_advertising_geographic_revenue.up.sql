SET ROLE planext4u_configuration_owner;
LOCK TABLE configuration.advertising_cash_receipts,configuration.advertising_cash_adjustments IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE configuration.advertising_geographic_roots (
    original_change_id text COLLATE "C" PRIMARY KEY REFERENCES configuration.advertising_cash_receipts(change_id),
    source_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    registered_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(registered_at))
);
CREATE TABLE configuration.advertising_geographic_heads (
    original_change_id text COLLATE "C" PRIMARY KEY REFERENCES configuration.advertising_geographic_roots(original_change_id),
    revision bigint NOT NULL CHECK(revision>0),
    change_id text COLLATE "C" NOT NULL UNIQUE
);
CREATE TABLE configuration.advertising_geographic_allocations (
    change_id text COLLATE "C" PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
    original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_geographic_roots(original_change_id),
    tenant_id uuid NOT NULL,
    country_code text COLLATE "C" NOT NULL CHECK(country_code ~ '^[A-Z]{2}$'),
    revision bigint NOT NULL CHECK(revision BETWEEN 1 AND 9007199254740991),
    requested_by uuid NOT NULL,
    approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
    request_sha256 text COLLATE "C" NOT NULL CHECK(request_sha256 ~ '^[a-f0-9]{64}$'),
    authority_id text COLLATE "C" NOT NULL CHECK(authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    reference text COLLATE "C" NOT NULL CHECK(reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    evidence_sha256 text COLLATE "C" NOT NULL CHECK(evidence_sha256 ~ '^[a-f0-9]{64}$'),
    claims jsonb NOT NULL CHECK(jsonb_typeof(claims)='object'),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(recorded_at)),
    UNIQUE(authority_id,reference), UNIQUE(original_change_id,revision)
);
CREATE INDEX advertising_geographic_allocations_scope ON configuration.advertising_geographic_allocations
    (tenant_id,country_code,recorded_at DESC,change_id DESC);
CREATE TABLE configuration.advertising_geographic_line_identities (
    original_change_id text COLLATE "C" NOT NULL REFERENCES configuration.advertising_geographic_roots(original_change_id),
    postal_code text COLLATE "C" NOT NULL CHECK(postal_code ~ '^[0-9]{4,10}$'),
    source_id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    PRIMARY KEY(original_change_id,postal_code)
);

INSERT INTO configuration.advertising_geographic_roots(original_change_id)
    SELECT change_id FROM configuration.advertising_cash_receipts;

CREATE FUNCTION configuration.fence_advertising_geographic_cash()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('franchise:'||NEW.tenant_id::text||':'||NEW.country_code,0));
    IF TG_TABLE_NAME='advertising_cash_receipts' THEN
        INSERT INTO configuration.advertising_geographic_roots(original_change_id) VALUES(NEW.change_id);
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION configuration.fence_advertising_geographic_cash() FROM PUBLIC;
CREATE TRIGGER advertising_cash_geographic_credit_fence AFTER INSERT ON configuration.advertising_cash_receipts
    FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();
CREATE TRIGGER advertising_cash_geographic_debit_fence BEFORE INSERT ON configuration.advertising_cash_adjustments
    FOR EACH ROW EXECUTE FUNCTION configuration.fence_advertising_geographic_cash();

CREATE FUNCTION configuration.validate_advertising_geographic_allocation()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    original configuration.advertising_cash_receipts%ROWTYPE;
    head configuration.advertising_geographic_heads%ROWTYPE;
    remaining bigint;
    expected_adjustments jsonb;
    latest_effective timestamptz;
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
    IF (SELECT count(*) FROM jsonb_object_keys(NEW.claims))<>11 OR octet_length(NEW.claims::text)>16777216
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
REVOKE ALL ON FUNCTION configuration.validate_advertising_geographic_allocation() FROM PUBLIC;

CREATE FUNCTION configuration.publish_advertising_geographic_allocation()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    INSERT INTO configuration.advertising_geographic_line_identities(original_change_id,postal_code)
    SELECT NEW.original_change_id,l->>'postal_code' FROM jsonb_array_elements(NEW.claims->'lines') l ON CONFLICT DO NOTHING;
    INSERT INTO configuration.advertising_geographic_heads(original_change_id,revision,change_id)
    VALUES(NEW.original_change_id,NEW.revision,NEW.change_id)
    ON CONFLICT(original_change_id) DO UPDATE SET revision=EXCLUDED.revision,change_id=EXCLUDED.change_id;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION configuration.publish_advertising_geographic_allocation() FROM PUBLIC;
CREATE TRIGGER advertising_geographic_allocation_validate BEFORE INSERT ON configuration.advertising_geographic_allocations
    FOR EACH ROW EXECUTE FUNCTION configuration.validate_advertising_geographic_allocation();
CREATE TRIGGER advertising_geographic_allocation_publish AFTER INSERT ON configuration.advertising_geographic_allocations
    FOR EACH ROW EXECUTE FUNCTION configuration.publish_advertising_geographic_allocation();
CREATE TRIGGER advertising_geographic_allocations_immutable BEFORE UPDATE OR DELETE ON configuration.advertising_geographic_allocations
    FOR EACH ROW EXECUTE FUNCTION configuration.advertising_evidence_immutable();
CREATE TRIGGER advertising_geographic_allocations_no_truncate BEFORE TRUNCATE ON configuration.advertising_geographic_allocations
    FOR EACH STATEMENT EXECUTE FUNCTION configuration.advertising_evidence_immutable();

CREATE VIEW configuration.advertising_geographic_status AS
SELECT r.change_id AS original_change_id,r.tenant_id,r.country_code,r.provider,r.currency,r.amount_minor AS original_minor,
    b.remaining_minor,root.source_id,root.registered_at,COALESCE(h.revision,0) AS revision,h.change_id,
    a.claims,a.evidence_sha256,a.recorded_at,
    COALESCE((a.claims->>'net_amount_minor')::numeric=b.remaining_minor,false) AS cash_current
FROM configuration.advertising_cash_receipts r
JOIN configuration.advertising_geographic_roots root ON root.original_change_id=r.change_id
JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_heads h ON h.original_change_id=r.change_id
LEFT JOIN configuration.advertising_geographic_allocations a ON a.change_id=h.change_id;

-- This is a source-owned projection for the subsequent franchise reader. An
-- unattributed credit is explicit and ineligible, never inferred as platform profit.
CREATE VIEW configuration.advertising_geographic_revenue_sources AS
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

REVOKE ALL ON configuration.advertising_geographic_roots,configuration.advertising_geographic_heads,
    configuration.advertising_geographic_line_identities,configuration.advertising_geographic_allocations,
    configuration.advertising_geographic_status,configuration.advertising_geographic_revenue_sources FROM PUBLIC;
GRANT SELECT,INSERT ON configuration.advertising_geographic_allocations TO planext4u_admin_runtime;
GRANT SELECT ON configuration.advertising_geographic_status,configuration.advertising_geographic_revenue_sources TO planext4u_admin_runtime;
COMMENT ON VIEW configuration.advertising_geographic_revenue_sources IS
    'Independently attributed verified net advertising cash. Ineligible rows block recognition after source changes. No SDK diagnostics or AdMob estimates establish money.';
RESET ROLE;
