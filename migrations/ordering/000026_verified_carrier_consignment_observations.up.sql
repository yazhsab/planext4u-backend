SET ROLE planext4u_ordering_owner;

-- Observation is isolated from both the human approval and the final
-- reservation. A renewed signature can be witnessed without spending a source.
CREATE TABLE ordering.carrier_consignment_verified_observations (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    customer_identity_id uuid NOT NULL,
    vendor_identity_id uuid NOT NULL,
    order_id uuid NOT NULL REFERENCES ordering.orders(id),
    shipment_id uuid REFERENCES ordering.shipments(id),
    ordering_revision bigint NOT NULL CHECK (ordering_revision BETWEEN 1 AND 9007199254740991),
    authority_id text NOT NULL CHECK (authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    generation_id uuid NOT NULL,
    consignment_reference text NOT NULL CHECK (consignment_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    evidence_reference text NOT NULL CHECK (evidence_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    provider_record_sha256 text NOT NULL CHECK (provider_record_sha256 ~ '^[a-f0-9]{64}$' AND provider_record_sha256<>repeat('0',64)),
    verification_key_sha256 text NOT NULL CHECK (verification_key_sha256 ~ '^[a-f0-9]{64}$' AND verification_key_sha256<>repeat('0',64)),
    attestation_sha256 text NOT NULL CHECK (attestation_sha256 ~ '^[a-f0-9]{64}$' AND attestation_sha256<>repeat('0',64)),
    issued_at timestamptz NOT NULL CHECK (isfinite(issued_at)),
    expires_at timestamptz NOT NULL CHECK (isfinite(expires_at) AND expires_at>issued_at AND expires_at-issued_at<=interval '5 minutes'),
    observed_at timestamptz NOT NULL CHECK (isfinite(observed_at) AND observed_at>=issued_at AND observed_at<expires_at),
    UNIQUE (authority_id,generation_id,evidence_reference,attestation_sha256),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL (
        ARRAY[id,tenant_id,customer_identity_id,vendor_identity_id,order_id,generation_id])),
    CHECK (shipment_id IS DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid)
);
REVOKE ALL ON ordering.carrier_consignment_verified_observations FROM PUBLIC;
CREATE INDEX carrier_consignment_observation_source_lookup ON ordering.carrier_consignment_verified_observations
    (tenant_id,country,order_id,ordering_revision,authority_id,generation_id,observed_at DESC,id DESC);
CREATE TRIGGER carrier_consignment_verified_observation_immutable BEFORE UPDATE OR DELETE OR TRUNCATE
    ON ordering.carrier_consignment_verified_observations FOR EACH STATEMENT
    EXECUTE FUNCTION ordering.reject_carrier_product_authority_mutation();
ALTER TABLE ordering.carrier_consignment_verified_observations ENABLE ALWAYS TRIGGER carrier_consignment_verified_observation_immutable;

CREATE FUNCTION ordering.record_verified_carrier_consignment_observation(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,
    p_authority text,p_generation uuid,p_consignment text,p_evidence text,p_provider_record text,p_verification_key text,
    p_attestation text,p_issued timestamptz,p_expires timestamptz
) RETURNS TABLE(observation_id uuid,observed_at timestamptz,replayed boolean)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    prior ordering.carrier_consignment_verified_observations%ROWTYPE;
    source ordering.orders%ROWTYPE;
    stamp timestamptz;
    issued_id uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG') AND p_revision BETWEEN 1 AND 9007199254740991) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_generation])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
        OR (p_authority ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_consignment ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND p_evidence ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_provider_record ~ '^[a-f0-9]{64}$'
            AND p_verification_key ~ '^[a-f0-9]{64}$' AND p_attestation ~ '^[a-f0-9]{64}$'
            AND p_provider_record<>repeat('0',64) AND p_verification_key<>repeat('0',64) AND p_attestation<>repeat('0',64)) IS NOT TRUE
        OR (isfinite(p_issued) AND isfinite(p_expires) AND p_expires>p_issued AND p_expires-p_issued<=interval '5 minutes') IS NOT TRUE
        OR NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,p_authority,p_generation)
    THEN RETURN; END IF;

    IF NOT pg_try_advisory_xact_lock(hashtextextended(
        jsonb_build_array('verified-carrier-consignment-observation-v1',p_authority,p_generation,p_evidence)::text,0))
    THEN RAISE serialization_failure USING MESSAGE='carrier consignment observation is busy'; END IF;
    stamp:=clock_timestamp();
    IF stamp<p_issued OR stamp>=p_expires THEN RETURN; END IF;

    SELECT o.* INTO source FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)
        =(p_order,p_tenant,p_country::char(2),p_customer);
    IF NOT FOUND THEN RETURN; END IF;
    IF p_shipment IS NOT NULL THEN
        IF NOT EXISTS (SELECT 1 FROM ordering.shipments s
            WHERE (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id)
                =(p_shipment,p_order,p_tenant,p_country::char(2),p_customer,p_vendor)) THEN RETURN; END IF;
    ELSE
        IF EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=p_order)
            OR jsonb_typeof(source.checkout_snapshot->'lines') IS DISTINCT FROM 'array' THEN RETURN; END IF;
        IF jsonb_array_length(source.checkout_snapshot->'lines') NOT BETWEEN 1 AND 250
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(source.checkout_snapshot->'lines') l
                WHERE l->>'vendor_id' IS DISTINCT FROM p_vendor::text) THEN RETURN; END IF;
    END IF;

    -- The provider's evidence identity cannot change scope, stable facts or
    -- verifier key. Only new issue/expiry stamps may produce a new observation.
    SELECT o.* INTO prior FROM ordering.carrier_consignment_verified_observations o
    WHERE (o.authority_id,o.generation_id,o.evidence_reference)=(p_authority,p_generation,p_evidence)
    ORDER BY o.attestation_sha256 LIMIT 1;
    IF FOUND AND (prior.tenant_id,prior.country,prior.customer_identity_id,prior.vendor_identity_id,prior.order_id,
        prior.shipment_id,prior.ordering_revision,prior.consignment_reference,prior.provider_record_sha256,prior.verification_key_sha256)
        IS DISTINCT FROM (p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_revision,p_consignment,p_provider_record,p_verification_key)
    THEN RAISE check_violation USING MESSAGE='carrier observation evidence identity has changed'; END IF;

    SELECT o.* INTO prior FROM ordering.carrier_consignment_verified_observations o
    WHERE (o.authority_id,o.generation_id,o.evidence_reference,o.attestation_sha256)=(p_authority,p_generation,p_evidence,p_attestation);
    IF FOUND THEN
        IF (prior.issued_at,prior.expires_at) IS DISTINCT FROM (p_issued,p_expires) THEN
            RAISE check_violation USING MESSAGE='carrier observation signed window has changed';
        END IF;
        RETURN QUERY SELECT prior.id,prior.observed_at,true;
        RETURN;
    END IF;
    stamp:=clock_timestamp();
    IF stamp<p_issued OR stamp>=p_expires THEN RETURN; END IF;
    issued_id:=gen_random_uuid();
    INSERT INTO ordering.carrier_consignment_verified_observations(id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,evidence_reference,provider_record_sha256,
        verification_key_sha256,attestation_sha256,issued_at,expires_at,observed_at)
    VALUES(issued_id,p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_revision,p_authority,p_generation,p_consignment,
        p_evidence,p_provider_record,p_verification_key,p_attestation,p_issued,p_expires,stamp);
    RETURN QUERY SELECT issued_id,stamp,false;
END $$;
REVOKE ALL ON FUNCTION ordering.record_verified_carrier_consignment_observation(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text,text,text,timestamptz,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA ordering TO planext4u_carrier_consignment_verifier_runtime;
GRANT EXECUTE ON FUNCTION ordering.record_verified_carrier_consignment_observation(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text,text,text,timestamptz,timestamptz)
    TO planext4u_carrier_consignment_verifier_runtime;

CREATE FUNCTION ordering.lock_verified_carrier_consignment_observation(
    p_observation uuid,p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,
    p_authority text,p_generation uuid,p_consignment text,p_provider_record text,p_verification_key text
) RETURNS TABLE(observation_id uuid,evidence_reference text,attestation_sha256 text,issued_at timestamptz,expires_at timestamptz,observed_at timestamptz)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,p_authority,p_generation)
    THEN RETURN; END IF;
    -- A future issuer may select the newest observation from exact maker
    -- terms. A reservation always supplies the actual selected identifier.
    RETURN QUERY SELECT o.id,o.evidence_reference,o.attestation_sha256,o.issued_at,o.expires_at,o.observed_at
    FROM ordering.carrier_consignment_verified_observations o
    WHERE (o.tenant_id,o.country,o.customer_identity_id,o.vendor_identity_id,o.order_id,o.ordering_revision,o.authority_id,
           o.generation_id,o.consignment_reference,o.provider_record_sha256,o.verification_key_sha256)
        =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment,
          p_provider_record,p_verification_key)
        AND (p_observation IS NULL OR o.id=p_observation) AND o.shipment_id IS NOT DISTINCT FROM p_shipment
        AND o.issued_at<=clock_timestamp() AND o.expires_at>clock_timestamp()
    ORDER BY o.observed_at DESC,o.id DESC LIMIT 1 FOR SHARE NOWAIT;
END $$;
REVOKE ALL ON FUNCTION ordering.lock_verified_carrier_consignment_observation(uuid,uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text,text,text) FROM PUBLIC;

ALTER TABLE ordering.carrier_consignment_evidence_reservations ADD COLUMN verified_observation_id uuid UNIQUE
    REFERENCES ordering.carrier_consignment_verified_observations(id);
CREATE FUNCTION ordering.guard_carrier_consignment_reservation_observation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF NEW.verified_observation_id IS NULL OR NOT EXISTS (SELECT 1 FROM ordering.lock_verified_carrier_consignment_observation(NEW.verified_observation_id,
        NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.vendor_identity_id,NEW.order_id,NEW.shipment_id,NEW.ordering_revision,
        NEW.authority_id,NEW.generation_id,NEW.consignment_reference,NEW.provider_record_sha256,NEW.verification_key_sha256) o
        WHERE (o.evidence_reference,o.attestation_sha256,o.issued_at,o.expires_at)
            =(NEW.evidence_reference,NEW.attestation_sha256,NEW.issued_at,NEW.expires_at)
            AND o.observed_at<=NEW.reserved_at)
    THEN RAISE check_violation USING MESSAGE='carrier reservation lacks the exact live isolated observation'; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.guard_carrier_consignment_reservation_observation() FROM PUBLIC;
CREATE TRIGGER carrier_consignment_verified_reservation_guard BEFORE INSERT ON ordering.carrier_consignment_evidence_reservations
    FOR EACH ROW EXECUTE FUNCTION ordering.guard_carrier_consignment_reservation_observation();
ALTER TABLE ordering.carrier_consignment_evidence_reservations ENABLE ALWAYS TRIGGER carrier_consignment_verified_reservation_guard;

-- Production consumers require the exact witnessed governance linkage.
CREATE OR REPLACE FUNCTION ordering.lock_verified_carrier_binding_source(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,
    p_revision bigint,p_authority text,p_generation uuid,p_consignment text
) RETURNS TABLE(payment_id uuid,method text,currency text,total_minor bigint,checkout_reference text,approval_sha256 text,
    approval_id uuid,approved_at timestamptz,expires_at timestamptz,ready_state_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN QUERY SELECT f.payment_id,f.method,f.currency,f.total_minor,f.checkout_reference,f.approval_sha256,
        a.id,a.approved_at,a.expires_at,ordering.carrier_ready_state_sha256(o.checkout_snapshot,
            CASE WHEN p_shipment IS NULL THEN o.state_snapshot ELSE s.state_snapshot END)
    FROM ordering.verify_carrier_product_custody(p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_revision,
        p_authority,p_generation,p_consignment) f
    JOIN ordering.carrier_product_custody_authorizations a ON
        (a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
         a.authority_id,a.generation_id,a.consignment_reference)
        =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    JOIN ordering.orders o ON o.id=p_order
    LEFT JOIN ordering.shipments s ON s.id=p_shipment;
END $$;

CREATE OR REPLACE FUNCTION ordering.find_approved_vendor_carrier_consignment(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint,p_approval uuid
) RETURNS TABLE(customer_identity_id uuid,authority_id text,generation_id uuid,consignment_reference text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT a.customer_identity_id,a.authority_id,a.generation_id,a.consignment_reference
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.id,a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)
        =(p_approval,p_tenant,p_country,p_vendor,p_order,p_revision) AND a.shipment_id IS NOT DISTINCT FROM p_shipment
$$;
RESET ROLE;
