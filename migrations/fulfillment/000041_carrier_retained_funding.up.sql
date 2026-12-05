SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.carrier_product_binding_authorizations DROP CONSTRAINT carrier_product_binding_authorizations_funding_version_check,
    ADD CONSTRAINT carrier_product_binding_authorizations_funding_version_check
        CHECK(funding_version IN ('hosted-capture-v1','checkout-tender-v1','retained-funding-v1'));
CREATE FUNCTION fulfillment.carrier_retained_funding_installed() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$ SELECT true $$;
REVOKE ALL ON FUNCTION fulfillment.carrier_retained_funding_installed() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.carrier_retained_funding_installed() TO planext4u_ordering_owner;
CREATE OR REPLACE FUNCTION fulfillment.bind_authorized_carrier_product(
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
    version text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('carrier-checkout-funding-cohort-v1',0))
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
    IF to_regprocedure('ordering.verify_carrier_shipment_funding(uuid,text,uuid,uuid,uuid,uuid,text,text,bigint,text)') IS NULL THEN
        IF to_regprocedure('ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text)') IS NULL THEN
            SELECT c.* INTO captured FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,p_customer,src.payment_id,
                src.checkout_reference,src.method,src.total_minor,src.currency) c;
            version:='hosted-capture-v1';
        ELSE
            SELECT c.* INTO captured FROM ordering.verify_carrier_product_funding(p_tenant,p_country,p_customer,p_order,src.payment_id,
                src.checkout_reference,src.method,src.total_minor,src.currency) c;
            version:=captured.funding_version;
        END IF;
    ELSE
        SELECT c.* INTO captured FROM ordering.verify_carrier_shipment_funding(p_tenant,p_country,p_customer,p_order,p_shipment,src.payment_id,
            src.checkout_reference,src.method,src.total_minor,src.currency) c;
        version:=captured.funding_version;
    END IF;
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
        checkout_reference,authorized_at,funding_version)
        VALUES(id,src.approval_id,src.ready_state_sha256,captured.capture_sha256,src.checkout_reference,stamp,version);
    RETURN QUERY SELECT id,stamp,false;
END $$;
CREATE FUNCTION fulfillment.carrier_retained_funding_used() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF EXISTS(SELECT 1 FROM fulfillment.carrier_product_binding_authorizations WHERE funding_version='retained-funding-v1') THEN RETURN true; END IF;
    IF to_regprocedure('ordering.carrier_retained_ack_used()') IS NOT NULL THEN RETURN ordering.carrier_retained_ack_used(); END IF;
    RETURN false;
END $$;
REVOKE ALL ON FUNCTION fulfillment.carrier_retained_funding_used() FROM PUBLIC;
CREATE OR REPLACE FUNCTION fulfillment.carrier_checkout_funding_used() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF EXISTS(SELECT 1 FROM fulfillment.carrier_product_binding_authorizations WHERE funding_version IN ('checkout-tender-v1','retained-funding-v1')) THEN RETURN true; END IF;
    IF to_regprocedure('ordering.carrier_retained_ack_used()') IS NOT NULL THEN RETURN ordering.carrier_retained_ack_used(); END IF;
    RETURN false;
END $$;
CREATE OR REPLACE FUNCTION fulfillment.carrier_checkout_funding_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(has_function_privilege(to_regprocedure('ordering.verify_carrier_shipment_funding(uuid,text,uuid,uuid,uuid,uuid,text,text,bigint,text)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text)'),'EXECUTE')
        AND has_function_privilege(to_regprocedure('ordering.carrier_retained_ack_used()'),'EXECUTE')
        AND ordering.carrier_checkout_funding_ready(),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;
RESET ROLE;
