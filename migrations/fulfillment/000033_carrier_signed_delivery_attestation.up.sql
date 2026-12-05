SET ROLE planext4u_fulfillment_owner;

CREATE TABLE fulfillment.carrier_signed_delivery_attestations (
    binding_id uuid PRIMARY KEY,
    event_sequence bigint NOT NULL,
    signed_at timestamptz NOT NULL CHECK (isfinite(signed_at)),
    attested_at timestamptz NOT NULL CHECK (isfinite(attested_at)),
    authenticator_sha256 text NOT NULL CHECK (authenticator_sha256 ~ '^[a-f0-9]{64}$'),
    FOREIGN KEY (binding_id,event_sequence) REFERENCES fulfillment.carrier_product_events(binding_id,sequence),
    CHECK (signed_at BETWEEN attested_at-interval '5 minutes' AND attested_at+interval '30 seconds')
);
REVOKE ALL ON fulfillment.carrier_signed_delivery_attestations FROM PUBLIC;
CREATE TRIGGER carrier_signed_delivery_attestation_immutable BEFORE UPDATE OR DELETE OR TRUNCATE
    ON fulfillment.carrier_signed_delivery_attestations FOR EACH STATEMENT
    EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
ALTER TABLE fulfillment.carrier_signed_delivery_attestations ENABLE ALWAYS TRIGGER carrier_signed_delivery_attestation_immutable;

CREATE FUNCTION fulfillment.attest_signed_carrier_product_delivery(
    p_tenant uuid,p_country text,p_binding uuid,p_authority text,p_generation uuid,p_consignment text,
    p_event text,p_sequence bigint,p_occurred timestamptz,p_signed timestamptz,p_body text,
    p_proof_reference text,p_proof_sha256 text,p_authenticator_sha256 text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    binding fulfillment.carrier_product_bindings%ROWTYPE;
    latest fulfillment.carrier_product_events%ROWTYPE;
    stamp timestamptz:=clock_timestamp();
BEGIN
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
REVOKE ALL ON FUNCTION fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_carrier_callback_runtime;
GRANT EXECUTE ON FUNCTION fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text)
    TO planext4u_carrier_callback_runtime;

CREATE FUNCTION fulfillment.read_attested_carrier_product_delivery(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_binding uuid,p_event text
) RETURNS TABLE(ordering_revision bigint,authority_id text,generation_id uuid,authorization_sha256 text,event_sequence bigint,
    occurred_at timestamptz,body_sha256 text,proof_sha256 text,attested_at timestamptz,consignment_reference text,bound_at timestamptz)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_binding])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
        OR (p_event ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('carrier-product-event:'||p_binding::text,0))
    THEN RETURN; END IF;

    RETURN QUERY SELECT b.ordering_revision,b.authority_id,b.generation_id,b.authorization_sha256,
        e.sequence,e.occurred_at,e.body_sha256,e.proof_sha256,a.attested_at,b.consignment_reference,b.bound_at
    FROM fulfillment.carrier_product_bindings b
    JOIN fulfillment.product_delivery_custody c ON (c.tenant_id,c.country,c.order_id,c.family)=(b.tenant_id,b.country,b.order_id,'CARRIER')
    JOIN LATERAL (SELECT e.* FROM fulfillment.carrier_product_events e
        WHERE e.binding_id=b.id ORDER BY e.sequence DESC LIMIT 1) e ON (e.event_id,e.stage)=(p_event,'DELIVERED')
    JOIN fulfillment.carrier_signed_delivery_attestations a ON (a.binding_id,a.event_sequence)=(e.binding_id,e.sequence)
    WHERE (b.id,b.tenant_id,b.country,b.customer_identity_id,b.vendor_identity_id,b.order_id)
        =(p_binding,p_tenant,p_country,p_customer,p_vendor,p_order) AND b.shipment_id IS NOT DISTINCT FROM p_shipment
        AND NOT EXISTS (SELECT 1 FROM fulfillment.delivery_tasks d WHERE
            (d.tenant_id,d.country,d.order_id,d.order_type)=(b.tenant_id,b.country,b.order_id,'PRODUCT'));
END $$;
REVOKE ALL ON FUNCTION fulfillment.read_attested_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_ordering_owner;
GRANT EXECUTE ON FUNCTION fulfillment.read_attested_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text)
    TO planext4u_ordering_owner;
COMMENT ON TABLE fulfillment.carrier_signed_delivery_attestations
    IS 'Isolated authenticated carrier callback evidence. A delivery observation without this witness never authorizes an order transition.';
RESET ROLE;
