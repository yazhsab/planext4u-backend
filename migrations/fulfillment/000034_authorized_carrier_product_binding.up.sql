SET ROLE planext4u_fulfillment_owner;

-- Provisioned separately from the application signing settings. Neither
-- the callback runtime nor the Transaction runtime can enable a generation.
CREATE TABLE fulfillment.carrier_product_authority_generations (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    authority_id text NOT NULL CHECK (authority_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    generation_id uuid NOT NULL,
    activated_at timestamptz NOT NULL CHECK (isfinite(activated_at)),
    expires_at timestamptz NOT NULL CHECK (isfinite(expires_at) AND expires_at>activated_at),
    revoked_at timestamptz CHECK (isfinite(revoked_at) AND revoked_at>=activated_at),
    PRIMARY KEY (tenant_id,country,authority_id,generation_id),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL (ARRAY[tenant_id,generation_id]))
);
CREATE TABLE fulfillment.carrier_product_binding_authorizations (
    binding_id uuid PRIMARY KEY REFERENCES fulfillment.carrier_product_bindings(id),
    approval_id uuid NOT NULL,
    ready_state_sha256 text NOT NULL CHECK (ready_state_sha256 ~ '^[a-f0-9]{64}$'),
    capture_sha256 text NOT NULL CHECK (capture_sha256 ~ '^[a-f0-9]{64}$'),
    checkout_reference text NOT NULL CHECK (checkout_reference ~ '^checkout-[a-f0-9]{16}$'),
    authorized_at timestamptz NOT NULL CHECK (isfinite(authorized_at))
);
REVOKE ALL ON fulfillment.carrier_product_authority_generations,fulfillment.carrier_product_binding_authorizations FROM PUBLIC;
CREATE TRIGGER carrier_product_binding_authorization_immutable BEFORE UPDATE OR DELETE OR TRUNCATE
    ON fulfillment.carrier_product_binding_authorizations FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.reject_carrier_product_history_mutation();
ALTER TABLE fulfillment.carrier_product_binding_authorizations ENABLE ALWAYS TRIGGER carrier_product_binding_authorization_immutable;

CREATE FUNCTION fulfillment.carrier_product_generation_active(p_tenant uuid,p_country text,p_authority text,p_generation uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM 1 FROM fulfillment.carrier_product_authority_generations g
        WHERE (g.tenant_id,g.country,g.authority_id,g.generation_id)=(p_tenant,p_country,p_authority,p_generation)
        AND g.activated_at<=clock_timestamp() AND g.expires_at>clock_timestamp() AND g.revoked_at IS NULL
        FOR SHARE NOWAIT;
    RETURN FOUND;
EXCEPTION WHEN lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION fulfillment.carrier_product_generation_active(uuid,text,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.carrier_product_generation_active(uuid,text,text,uuid) TO planext4u_ordering_owner;

CREATE FUNCTION fulfillment.bind_authorized_carrier_product(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,
    p_revision bigint,p_authority text,p_generation uuid,p_consignment text
) RETURNS TABLE(binding_id uuid,bound_at timestamptz,replayed boolean)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    existing fulfillment.carrier_product_bindings%ROWTYPE;
    src record;
    captured record;
    stamp timestamptz;
    id uuid;
    binding_digest text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,p_authority,p_generation)
    THEN RETURN; END IF;

    -- A replay of the original persisted command never backfills an old
    -- unverified binding, even if it was written in the correct scope.
    SELECT b.* INTO existing FROM fulfillment.carrier_product_bindings b
        JOIN fulfillment.carrier_product_binding_authorizations a ON a.binding_id=b.id
        WHERE (b.tenant_id,b.country,b.customer_identity_id,b.vendor_identity_id,b.order_id,b.ordering_revision,
            b.authority_id,b.generation_id,b.consignment_reference)
            =(p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,p_authority,p_generation,p_consignment)
        AND b.shipment_id IS NOT DISTINCT FROM p_shipment;
    IF FOUND THEN RETURN QUERY SELECT existing.id,existing.bound_at,true; RETURN; END IF;

    SELECT s.* INTO src FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,
        p_revision,p_authority,p_generation,p_consignment) s;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT c.* INTO captured FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,p_customer,src.payment_id,
        src.checkout_reference,src.method,src.total_minor,src.currency) c;
    IF NOT FOUND THEN RETURN; END IF;
    stamp:=clock_timestamp();
    IF stamp NOT BETWEEN src.approved_at AND src.expires_at OR stamp=src.expires_at
    THEN RETURN; END IF;

    binding_digest:=encode(sha256(convert_to('p4u-carrier-product-authorization-v1','UTF8')||decode('00','hex')||
        convert_to(src.approval_sha256,'UTF8')||decode('00','hex')||convert_to(captured.capture_sha256,'UTF8')),'hex');
    id:=gen_random_uuid();
    INSERT INTO fulfillment.carrier_product_bindings(id,tenant_id,country,customer_identity_id,vendor_identity_id,order_id,
        shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,payment_id,payment_method,captured_minor,
        currency,authorization_sha256,bound_at)
        VALUES(id,p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_revision,p_authority,p_generation,p_consignment,
        src.payment_id,src.method,src.total_minor,src.currency,binding_digest,stamp);
    INSERT INTO fulfillment.carrier_product_binding_authorizations(binding_id,approval_id,ready_state_sha256,capture_sha256,
        checkout_reference,authorized_at)
        VALUES(id,src.approval_id,src.ready_state_sha256,captured.capture_sha256,src.checkout_reference,stamp);
    RETURN QUERY SELECT id,stamp,false;
END $$;
REVOKE ALL ON FUNCTION fulfillment.bind_authorized_carrier_product(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.bind_authorized_carrier_product(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text)
    TO planext4u_fulfillment_runtime;

CREATE FUNCTION fulfillment.read_verified_carrier_product_delivery(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_binding uuid,p_event text
) RETURNS TABLE(ordering_revision bigint,authority_id text,generation_id uuid,authorization_sha256 text,body_sha256 text,proof_sha256 text,
    consignment_reference text,bound_at timestamptz,occurred_at timestamptz,attested_at timestamptz,
    approval_id uuid,ready_state_sha256 text,capture_sha256 text,checkout_reference text,
    payment_id uuid,payment_method text,captured_minor bigint,currency text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN QUERY SELECT e.ordering_revision,e.authority_id,e.generation_id,e.authorization_sha256,e.body_sha256,e.proof_sha256,
        e.consignment_reference,e.bound_at,e.occurred_at,e.attested_at,a.approval_id,a.ready_state_sha256,a.capture_sha256,a.checkout_reference,
        b.payment_id,b.payment_method,b.captured_minor,b.currency
    FROM fulfillment.read_attested_carrier_product_delivery(p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_binding,p_event) e
    JOIN fulfillment.carrier_product_binding_authorizations a ON a.binding_id=p_binding AND a.authorized_at=e.bound_at
    JOIN fulfillment.carrier_product_bindings b ON b.id=a.binding_id
    WHERE fulfillment.carrier_product_generation_active(p_tenant,p_country,e.authority_id,e.generation_id);
END $$;
REVOKE ALL ON FUNCTION fulfillment.read_verified_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.read_verified_carrier_product_delivery(uuid,text,uuid,uuid,uuid,uuid,uuid,text) TO planext4u_ordering_owner;
RESET ROLE;
