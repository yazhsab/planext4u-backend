SET ROLE planext4u_ordering_owner;

-- An independent consignment approval is required before the carrier
-- runtime can bind a purchased shipment. This cohort intentionally grants
-- no runtime authoring privileges for approvals.
CREATE TABLE ordering.carrier_product_custody_authorizations (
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
    approved_by uuid NOT NULL,
    attestation_sha256 text NOT NULL CHECK (attestation_sha256 ~ '^[a-f0-9]{64}$'),
    approved_at timestamptz NOT NULL CHECK (isfinite(approved_at)),
    expires_at timestamptz NOT NULL CHECK (isfinite(expires_at) AND expires_at>approved_at),
    UNIQUE NULLS NOT DISTINCT (tenant_id,country,order_id,shipment_id,ordering_revision),
    UNIQUE (authority_id,generation_id,consignment_reference),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL (
        ARRAY[id,tenant_id,customer_identity_id,vendor_identity_id,order_id,generation_id,approved_by])),
    CHECK (shipment_id IS DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid)
);
REVOKE ALL ON ordering.carrier_product_custody_authorizations FROM PUBLIC;

CREATE FUNCTION ordering.reject_carrier_product_authority_mutation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE check_violation USING MESSAGE='carrier Product consignment approval is immutable';
END $$;
REVOKE ALL ON FUNCTION ordering.reject_carrier_product_authority_mutation() FROM PUBLIC;
CREATE TRIGGER carrier_product_authority_immutable BEFORE UPDATE OR DELETE OR TRUNCATE
    ON ordering.carrier_product_custody_authorizations FOR EACH STATEMENT
    EXECUTE FUNCTION ordering.reject_carrier_product_authority_mutation();
ALTER TABLE ordering.carrier_product_custody_authorizations ENABLE ALWAYS TRIGGER carrier_product_authority_immutable;

CREATE FUNCTION ordering.verify_carrier_product_custody(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,
    p_revision bigint,p_authority text,p_generation uuid,p_consignment text
) RETURNS TABLE(payment_id uuid,method text,currency text,total_minor bigint,checkout_reference text,approval_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    original ordering.orders%ROWTYPE;
    shipment ordering.shipments%ROWTYPE;
    snapshot jsonb;
    source_currency text;
    source_minor numeric;
    source_payment text;
    source_method text;
    source_reference text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_generation])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
        OR (p_revision BETWEEN 1 AND 9007199254740991) IS NOT TRUE
        OR (p_authority ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$' AND p_consignment ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN; END IF;

    SELECT a.* INTO approved FROM ordering.carrier_product_custody_authorizations a
    WHERE (a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,a.authority_id,a.generation_id,a.consignment_reference)
        =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment AND a.approved_at<=clock_timestamp() AND a.expires_at>clock_timestamp();
    IF NOT FOUND THEN RETURN; END IF;
    SELECT o.* INTO original FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)=(p_order,p_tenant,p_country::char(2),p_customer)
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    snapshot:=original.checkout_snapshot;
    source_currency:=CASE p_country WHEN 'IN' THEN 'INR' ELSE 'NGN' END;
    source_method:=CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END;
    source_minor:=ordering.saved_address_shipment_minor(snapshot->'total',source_currency);
    source_payment:=snapshot->>'payment_id';
    source_reference:=snapshot->>'checkout_reference';
    IF (original.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND original.state_snapshot->>'id'=p_order::text AND original.state_snapshot->>'status'=original.status
        AND original.state_snapshot->'revision'=to_jsonb(original.revision) AND original.state_snapshot->'snapshot'=snapshot
        AND NOT (original.state_snapshot ?| ARRAY['return','returns','proof'])
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT (snapshot ?| ARRAY['qcommerce_route','cash_tender'])
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',source_currency)=0
        AND source_minor BETWEEN 1 AND 9007199254740991 AND snapshot->>'payment_method'=source_method
        AND source_payment ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND source_payment<>'00000000-0000-0000-0000-000000000000'
        AND source_reference ~ '^checkout-[a-f0-9]{16}$'
        AND jsonb_typeof(snapshot->'lines')='array') IS NOT TRUE THEN RETURN; END IF;
    IF jsonb_array_length(snapshot->'lines') NOT BETWEEN 1 AND 250 THEN RETURN; END IF;

    IF p_shipment IS NULL THEN
        IF original.status<>'READY_FOR_HANDOVER' OR original.revision<>p_revision OR original.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=p_order)
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(snapshot->'lines') AS line WHERE line->>'vendor_id' IS DISTINCT FROM p_vendor::text)
        THEN RETURN; END IF;
    ELSE
        SELECT s.* INTO shipment FROM ordering.shipments s WHERE
            (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.status,s.revision)
            =(p_shipment,p_order,p_tenant,p_country::char(2),p_customer,p_vendor,'READY_FOR_HANDOVER',p_revision)
            FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(original.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN RETURN; END IF;
        IF jsonb_array_length(original.state_snapshot->'shipments') NOT BETWEEN 2 AND 250 THEN RETURN; END IF;
        IF (shipment.state_snapshot->>'id'=p_shipment::text AND shipment.state_snapshot->>'vendor_id'=p_vendor::text
            AND shipment.state_snapshot->>'status'='READY_FOR_HANDOVER' AND shipment.state_snapshot->'revision'=to_jsonb(p_revision)
            AND NOT (shipment.state_snapshot ?| ARRAY['proof','refund_state','cash_wallet_applied'])
            AND shipment.state_snapshot->'lines'=(SELECT jsonb_agg(line ORDER BY ordinal)
                FROM jsonb_array_elements(snapshot->'lines') WITH ORDINALITY AS owned(line,ordinal) WHERE line->>'vendor_id'=p_vendor::text)
            AND (SELECT count(*)=1 FROM jsonb_array_elements(original.state_snapshot->'shipments') AS part WHERE part=shipment.state_snapshot))
            IS NOT TRUE THEN RETURN; END IF;
    END IF;

    RETURN QUERY SELECT source_payment::uuid,source_method,source_currency,source_minor::bigint,source_reference,
        encode(sha256(convert_to(jsonb_build_array('carrier-product-ordering-authorization-v1',approved.id,p_tenant,p_country,p_customer,p_vendor,
            p_order,p_shipment,p_revision,p_authority,p_generation,p_consignment,approved.approved_by,approved.attestation_sha256,
            extract(epoch FROM approved.approved_at),extract(epoch FROM approved.expires_at),snapshot,shipment.state_snapshot)::text,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION ordering.verify_carrier_product_custody(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.verify_carrier_product_custody(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text)
    TO planext4u_fulfillment_runtime;
COMMENT ON FUNCTION ordering.verify_carrier_product_custody(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text)
    IS 'Restricts carrier custody to an independently approved exact READY_FOR_HANDOVER Product source and returns only its scoped prepaid Checkout binding.';
RESET ROLE;
