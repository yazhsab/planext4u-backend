SET ROLE planext4u_fulfillment_owner;

-- Establish a clean event boundary before the dedicated ingress takes ownership.
LOCK TABLE fulfillment.carrier_product_binding_authorizations, fulfillment.carrier_product_events IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (
        SELECT 1 FROM fulfillment.carrier_product_events e
        JOIN fulfillment.carrier_product_binding_authorizations a ON a.binding_id=e.binding_id
    ) THEN
        RAISE EXCEPTION 'cannot admit authoritative carrier callbacks with unverified event history';
    END IF;
END $$;

CREATE FUNCTION fulfillment.authoritative_carrier_binding(p_binding uuid) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog
RETURN EXISTS (SELECT 1 FROM fulfillment.carrier_product_binding_authorizations a WHERE a.binding_id=p_binding);
REVOKE ALL ON FUNCTION fulfillment.authoritative_carrier_binding(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.authoritative_carrier_binding(uuid) TO planext4u_fulfillment_runtime;

-- This trigger is deliberately SECURITY INVOKER. Only owner functions may
-- append an observation for a binding minted by the production authority.
CREATE FUNCTION fulfillment.require_isolated_carrier_event_writer() RETURNS trigger
LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog AS $$
BEGIN
    IF current_user<>'planext4u_fulfillment_owner' AND fulfillment.authoritative_carrier_binding(NEW.binding_id) THEN
        RAISE insufficient_privilege USING MESSAGE='carrier callback ingress authority is required';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION fulfillment.require_isolated_carrier_event_writer() FROM PUBLIC;
CREATE TRIGGER carrier_isolated_event_writer BEFORE INSERT ON fulfillment.carrier_product_events
    FOR EACH ROW EXECUTE FUNCTION fulfillment.require_isolated_carrier_event_writer();
ALTER TABLE fulfillment.carrier_product_events ENABLE ALWAYS TRIGGER carrier_isolated_event_writer;

-- The historical fixture entry point cannot write events for bindings
-- minted by the production authority.
CREATE OR REPLACE FUNCTION fulfillment.attest_signed_carrier_product_delivery(
    p_tenant uuid,p_country text,p_binding uuid,p_authority text,p_generation uuid,p_consignment text,
    p_event text,p_sequence bigint,p_occurred timestamptz,p_signed timestamptz,p_body text,
    p_proof_reference text,p_proof_sha256 text,p_authenticator_sha256 text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    binding fulfillment.carrier_product_bindings%ROWTYPE;
    latest fulfillment.carrier_product_events%ROWTYPE;
    stamp timestamptz:=clock_timestamp();
BEGIN
    IF fulfillment.authoritative_carrier_binding(p_binding) THEN RETURN false; END IF;
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_binding,p_generation])) IS NOT TRUE
        OR (p_sequence BETWEEN 2 AND 9007199254740991) IS NOT TRUE
        OR (isfinite(p_occurred) AND isfinite(p_signed) AND p_occurred<=p_signed
            AND p_signed BETWEEN stamp-interval '5 minutes' AND stamp+interval '30 seconds') IS NOT TRUE
        OR (p_authority ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_consignment ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND p_event ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_proof_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND p_body ~ '^[a-f0-9]{64}$' AND p_proof_sha256 ~ '^[a-f0-9]{64}$' AND p_authenticator_sha256 ~ '^[a-f0-9]{64}$') IS NOT TRUE
    THEN RETURN false; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('carrier-product-event:'||p_binding::text,0)) THEN
        RAISE SQLSTATE '40001' USING MESSAGE='carrier event processing is busy';
    END IF;

    SELECT b.* INTO binding FROM fulfillment.carrier_product_bindings b
    WHERE (b.id,b.tenant_id,b.country,b.authority_id,b.generation_id,b.consignment_reference)
        =(p_binding,p_tenant,p_country,p_authority,p_generation,p_consignment);
    IF NOT FOUND OR NOT EXISTS (SELECT 1 FROM fulfillment.product_delivery_custody c
        WHERE (c.tenant_id,c.country,c.order_id,c.family)=(binding.tenant_id,binding.country,binding.order_id,'CARRIER'))
        OR EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d
        WHERE (d.tenant_id,d.country,d.order_id,d.order_type)=(binding.tenant_id,binding.country,binding.order_id,'PRODUCT'))
    THEN RETURN false; END IF;

    SELECT e.* INTO latest FROM fulfillment.carrier_product_events e
        WHERE e.binding_id=p_binding ORDER BY e.sequence DESC LIMIT 1;
    IF NOT FOUND THEN RETURN false; END IF;
    IF latest.stage IN ('CUSTODY_ACCEPTED','IN_TRANSIT') THEN
        IF p_sequence<>latest.sequence+1 OR p_occurred<latest.occurred_at THEN RETURN false; END IF;
        INSERT INTO fulfillment.carrier_product_events(binding_id,authority_id,generation_id,event_id,sequence,stage,
            occurred_at,issued_at,observed_at,body_sha256,proof_reference,proof_sha256)
            VALUES(p_binding,p_authority,p_generation,p_event,p_sequence,'DELIVERED',p_occurred,p_signed,stamp,p_body,p_proof_reference,p_proof_sha256);
    ELSIF (latest.stage,latest.event_id,latest.sequence,latest.occurred_at,latest.body_sha256,latest.proof_reference,latest.proof_sha256)
            IS DISTINCT FROM ('DELIVERED',p_event,p_sequence,p_occurred,p_body,p_proof_reference,p_proof_sha256)
    THEN RETURN false; END IF;

    INSERT INTO fulfillment.carrier_signed_delivery_attestations(binding_id,event_sequence,signed_at,attested_at,authenticator_sha256)
        VALUES(p_binding,p_sequence,p_signed,stamp,p_authenticator_sha256) ON CONFLICT (binding_id) DO NOTHING;
    RETURN EXISTS (SELECT 1 FROM fulfillment.carrier_signed_delivery_attestations a
        WHERE (a.binding_id,a.event_sequence)=(p_binding,p_sequence));
END $$;

CREATE FUNCTION fulfillment.apply_signed_carrier_product_callback(
    p_tenant uuid,p_country text,p_binding uuid,p_authority text,p_generation uuid,p_consignment text,
    p_event text,p_sequence bigint,p_stage text,p_occurred timestamptz,p_signed timestamptz,p_body text,
    p_proof_reference text,p_proof_sha256 text,p_authenticator_sha256 text
) RETURNS TABLE(observed_at timestamptz,replayed boolean)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    prior fulfillment.carrier_product_events%ROWTYPE;
    stamp timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG') AND
            '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_binding,p_generation])) IS NOT TRUE
        OR (p_sequence BETWEEN 1 AND 9007199254740991 AND isfinite(p_occurred) AND isfinite(p_signed) AND p_occurred<=p_signed) IS NOT TRUE
        OR (p_authority ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_consignment ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND p_event ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
            AND p_body ~ '^[a-f0-9]{64}$' AND p_authenticator_sha256 ~ '^[a-f0-9]{64}$') IS NOT TRUE
        OR ((p_stage='DELIVERED' AND p_proof_reference ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_proof_sha256 ~ '^[a-f0-9]{64}$')
            OR (p_stage IN ('CUSTODY_ACCEPTED','IN_TRANSIT','EXCEPTION') AND p_proof_reference IS NULL AND p_proof_sha256 IS NULL)) IS NOT TRUE
    THEN RETURN; END IF;

    IF NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,p_authority,p_generation) THEN RETURN; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('carrier-product-event:'||p_binding::text,0)) THEN
        RAISE serialization_failure USING MESSAGE='carrier event processing is busy';
    END IF;
    stamp:=clock_timestamp();
    IF p_signed NOT BETWEEN stamp-interval '5 minutes' AND stamp+interval '30 seconds' OR NOT EXISTS (
        SELECT 1 FROM fulfillment.carrier_product_bindings b
        JOIN fulfillment.carrier_product_binding_authorizations a ON a.binding_id=b.id AND a.authorized_at=b.bound_at
        WHERE (b.id,b.tenant_id,b.country,b.authority_id,b.generation_id,b.consignment_reference)
            =(p_binding,p_tenant,p_country,p_authority,p_generation,p_consignment)
    ) THEN RETURN; END IF;

    SELECT e.* INTO prior FROM fulfillment.carrier_product_events e
        WHERE (e.authority_id,e.generation_id,e.event_id)=(p_authority,p_generation,p_event);
    IF FOUND THEN
        IF (prior.binding_id,prior.sequence,prior.stage,prior.occurred_at,prior.body_sha256,prior.proof_reference,prior.proof_sha256)
            IS DISTINCT FROM (p_binding,p_sequence,p_stage,p_occurred,p_body,p_proof_reference,p_proof_sha256) THEN
            RAISE check_violation USING MESSAGE='carrier event differs from its original receipt';
        END IF;
        IF p_stage='DELIVERED' AND NOT EXISTS (
            SELECT 1 FROM fulfillment.carrier_signed_delivery_attestations a WHERE (a.binding_id,a.event_sequence)=(p_binding,p_sequence)
        ) THEN RETURN; END IF;
        RETURN QUERY SELECT prior.observed_at,true;
        RETURN;
    END IF;

    INSERT INTO fulfillment.carrier_product_events(binding_id,authority_id,generation_id,event_id,sequence,stage,
        occurred_at,issued_at,observed_at,body_sha256,proof_reference,proof_sha256)
        VALUES(p_binding,p_authority,p_generation,p_event,p_sequence,p_stage,p_occurred,p_signed,stamp,p_body,p_proof_reference,p_proof_sha256);
    IF p_stage='DELIVERED' THEN
        INSERT INTO fulfillment.carrier_signed_delivery_attestations(binding_id,event_sequence,signed_at,attested_at,authenticator_sha256)
            VALUES(p_binding,p_sequence,p_signed,stamp,p_authenticator_sha256);
    END IF;
    RETURN QUERY SELECT stamp,false;
END $$;
REVOKE ALL ON FUNCTION fulfillment.apply_signed_carrier_product_callback(uuid,text,uuid,text,uuid,text,text,bigint,text,timestamptz,timestamptz,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.apply_signed_carrier_product_callback(uuid,text,uuid,text,uuid,text,text,bigint,text,timestamptz,timestamptz,text,text,text,text)
    TO planext4u_carrier_callback_runtime;

RESET ROLE;
