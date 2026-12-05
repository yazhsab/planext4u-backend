SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.carrier_ready_state_sha256(p_checkout jsonb,p_ready jsonb) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT encode(sha256(convert_to(jsonb_build_array('carrier-ready-order-source-v1',p_checkout,p_ready)::text,'UTF8')),'hex')
$$;
REVOKE ALL ON FUNCTION ordering.carrier_ready_state_sha256(jsonb,jsonb) FROM PUBLIC;

CREATE FUNCTION ordering.lock_verified_carrier_binding_source(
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
    JOIN ordering.orders o ON o.id=p_order
    LEFT JOIN ordering.shipments s ON s.id=p_shipment;
END $$;
REVOKE ALL ON FUNCTION ordering.lock_verified_carrier_binding_source(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA ordering TO planext4u_fulfillment_owner;
GRANT EXECUTE ON FUNCTION ordering.lock_verified_carrier_binding_source(uuid,text,uuid,uuid,uuid,uuid,bigint,text,uuid,text)
    TO planext4u_fulfillment_owner;

CREATE TABLE ordering.carrier_delivery_acknowledgments (
    binding_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    customer_identity_id uuid NOT NULL,
    vendor_identity_id uuid NOT NULL,
    order_id uuid NOT NULL REFERENCES ordering.orders(id),
    shipment_id uuid REFERENCES ordering.shipments(id),
    authority_id text NOT NULL,
    generation_id uuid NOT NULL,
    approval_id uuid NOT NULL REFERENCES ordering.carrier_product_custody_authorizations(id),
    event_id text NOT NULL,
    authorization_sha256 text NOT NULL CHECK (authorization_sha256 ~ '^[a-f0-9]{64}$'),
    body_sha256 text NOT NULL CHECK (body_sha256 ~ '^[a-f0-9]{64}$'),
    proof_sha256 text NOT NULL CHECK (proof_sha256 ~ '^[a-f0-9]{64}$'),
    original_revision bigint NOT NULL CHECK (original_revision BETWEEN 1 AND 9007199254740990),
    resulting_order_revision bigint NOT NULL CHECK (resulting_order_revision BETWEEN 2 AND 9007199254740991),
    resulting_order_status text NOT NULL,
    checkout_sha256 text NOT NULL CHECK (checkout_sha256 ~ '^[a-f0-9]{64}$'),
    timeline_sha256 text NOT NULL CHECK (timeline_sha256 ~ '^[a-f0-9]{64}$'),
    sibling_state_sha256 text NOT NULL CHECK (sibling_state_sha256 ~ '^[a-f0-9]{64}$'),
    occurred_at timestamptz NOT NULL CHECK (isfinite(occurred_at)),
    acknowledged_at timestamptz NOT NULL CHECK (isfinite(acknowledged_at) AND acknowledged_at>=occurred_at),
    UNIQUE NULLS NOT DISTINCT (tenant_id,country,order_id,shipment_id),
    UNIQUE (authority_id,generation_id,event_id)
);
REVOKE ALL ON ordering.carrier_delivery_acknowledgments FROM PUBLIC;
CREATE TRIGGER carrier_delivery_acknowledgments_immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON ordering.carrier_delivery_acknowledgments
    FOR EACH STATEMENT EXECUTE FUNCTION ordering.reject_carrier_product_authority_mutation();
ALTER TABLE ordering.carrier_delivery_acknowledgments ENABLE ALWAYS TRIGGER carrier_delivery_acknowledgments_immutable;

CREATE FUNCTION ordering.carrier_ack_json_sha256(p_value jsonb) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT encode(sha256(convert_to(COALESCE(p_value,'[]'::jsonb)::text,'UTF8')),'hex')
$$;
REVOKE ALL ON FUNCTION ordering.carrier_ack_json_sha256(jsonb) FROM PUBLIC;

CREATE FUNCTION ordering.carrier_ack_siblings_sha256(p_order uuid,p_shipment uuid) RETURNS text
LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT ordering.carrier_ack_json_sha256(jsonb_agg(jsonb_build_array(s.id,s.revision,s.status,s.state_snapshot) ORDER BY s.id))
    FROM ordering.shipments s WHERE s.order_id=p_order AND s.id IS DISTINCT FROM p_shipment
$$;
REVOKE ALL ON FUNCTION ordering.carrier_ack_siblings_sha256(uuid,uuid) FROM PUBLIC;

-- A source proof may reserve the immutable acknowledgement, but commit
-- requires the existing Ordering state and notification to be persisted in
-- the same transaction. Calling the owner entrypoint alone cannot emit ACK.
CREATE FUNCTION ordering.require_carrier_delivery_transition() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    o ordering.orders%ROWTYPE;
    s ordering.shipments%ROWTYPE;
    snapshot jsonb;
    history jsonb;
BEGIN
    SELECT x.* INTO o FROM ordering.orders x WHERE
        (x.id,x.tenant_id,x.country,x.customer_identity_id,x.revision,x.status,x.updated_at)
        =(NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,NEW.resulting_order_revision,
           NEW.resulting_order_status,NEW.acknowledged_at);
    IF NOT FOUND OR ordering.carrier_ack_json_sha256(o.checkout_snapshot)<>NEW.checkout_sha256
        OR ordering.carrier_ack_siblings_sha256(NEW.order_id,NEW.shipment_id)<>NEW.sibling_state_sha256
        OR (o.state_snapshot->>'id',o.state_snapshot->>'status',o.state_snapshot->'revision',o.state_snapshot->'snapshot')
            IS DISTINCT FROM (o.id::text,o.status,to_jsonb(o.revision),o.checkout_snapshot)
        OR NOT EXISTS (SELECT 1 FROM ordering.notification_intents n WHERE
            (n.tenant_id,n.country,n.customer_identity_id,n.order_id,n.order_revision,n.status,n.created_at)
            =(NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,NEW.order_id,NEW.resulting_order_revision,
               NEW.resulting_order_status,NEW.acknowledged_at))
    THEN RAISE check_violation USING MESSAGE='missing atomic carrier order transition'; END IF;
    IF NEW.shipment_id IS NULL THEN
        snapshot:=o.state_snapshot;
    ELSE
        SELECT x.* INTO s FROM ordering.shipments x WHERE
            (x.id,x.order_id,x.tenant_id,x.country,x.customer_identity_id,x.vendor_identity_id,x.revision,x.status,x.updated_at)
            =(NEW.shipment_id,NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,NEW.vendor_identity_id,
               NEW.original_revision+1,'DELIVERED_PENDING_CONFIRMATION',NEW.acknowledged_at);
        IF NOT FOUND OR (SELECT count(*) FROM jsonb_array_elements(o.state_snapshot->'shipments') e WHERE e=s.state_snapshot)<>1
        THEN RAISE check_violation USING MESSAGE='missing atomic carrier shipment transition'; END IF;
        snapshot:=s.state_snapshot;
    END IF;
    history:=snapshot->'timeline';
    IF (snapshot->>'status'='DELIVERED_PENDING_CONFIRMATION' AND snapshot->'revision'=to_jsonb(NEW.original_revision+1)
        AND NOT snapshot?'proof' AND jsonb_typeof(history)='array'
        AND history #>> '{-1,status}'='DELIVERED_PENDING_CONFIRMATION' AND history #>> '{-1,actor}'='CARRIER'
        AND history #>> '{-1,reason}'='Carrier delivery evidence verified'
        AND ordering.saved_address_shipment_time(history #>> '{-1,created_at}')=NEW.acknowledged_at
        AND ordering.carrier_ack_json_sha256(history - (-1))=NEW.timeline_sha256) IS NOT TRUE
    THEN RAISE check_violation USING MESSAGE='missing canonical carrier delivery timeline'; END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION ordering.require_carrier_delivery_transition() FROM PUBLIC;
CREATE CONSTRAINT TRIGGER carrier_delivery_ack_requires_transition AFTER INSERT ON ordering.carrier_delivery_acknowledgments
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ordering.require_carrier_delivery_transition();
ALTER TABLE ordering.carrier_delivery_acknowledgments ENABLE ALWAYS TRIGGER carrier_delivery_ack_requires_transition;

CREATE FUNCTION ordering.prepare_carrier_delivery_ack(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_binding uuid,p_event text,p_revision bigint
) RETURNS TABLE(authority_id text,generation_id uuid,order_revision bigint,source_revision bigint,acknowledged_at timestamptz,replayed boolean)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    prior ordering.carrier_delivery_acknowledgments%ROWTYPE;
    o ordering.orders%ROWTYPE;
    s ordering.shipments%ROWTYPE;
    ready_state jsonb;
    witness record;
    captured record;
    expected_status text:='DELIVERED_PENDING_CONFIRMATION';
    stamp timestamptz;
    ranks text[]:=ARRAY['PENDING_PAYMENT','PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER','ASSIGNED','PICKED_UP',
        'OUT_FOR_DELIVERY','DELIVERED_PENDING_CONFIRMATION','COMPLETED'];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG') AND p_revision BETWEEN 1 AND 9007199254740990
            AND p_event ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$') IS NOT TRUE
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_binding])) IS NOT TRUE
        OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
    THEN RETURN; END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN
        RAISE SQLSTATE '40001' USING MESSAGE='carrier ordering is busy';
    END IF;
    SELECT a.* INTO prior FROM ordering.carrier_delivery_acknowledgments a WHERE a.binding_id=p_binding;
    IF FOUND THEN
        IF (prior.tenant_id,prior.country,prior.customer_identity_id,prior.vendor_identity_id,prior.order_id,prior.event_id,prior.original_revision)
                =(p_tenant,p_country,p_customer,p_vendor,p_order,p_event,p_revision)
            AND prior.shipment_id IS NOT DISTINCT FROM p_shipment
            AND fulfillment.carrier_product_generation_active(p_tenant,p_country,prior.authority_id,prior.generation_id)
        THEN RETURN QUERY SELECT prior.authority_id,prior.generation_id,prior.resulting_order_revision,
            prior.original_revision+1,prior.acknowledged_at,true; END IF;
        RETURN;
    END IF;
    SELECT e.* INTO witness FROM fulfillment.read_verified_carrier_product_delivery(
        p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,p_binding,p_event) e;
    IF NOT FOUND OR witness.ordering_revision<>p_revision THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM ordering.carrier_product_custody_authorizations a WHERE
        (a.id,a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
        a.authority_id,a.generation_id,a.consignment_reference)
        =(witness.approval_id,p_tenant,p_country,p_customer,p_vendor,p_order,p_revision,witness.authority_id,
          witness.generation_id,witness.consignment_reference)
        AND a.shipment_id IS NOT DISTINCT FROM p_shipment AND a.approved_at<=witness.bound_at AND a.expires_at>witness.bound_at)
    THEN RETURN; END IF;

    SELECT x.* INTO o FROM ordering.orders x WHERE (x.id,x.tenant_id,x.country,x.customer_identity_id)
        =(p_order,p_tenant,p_country::char(2),p_customer) FOR UPDATE NOWAIT;
    IF NOT FOUND OR o.revision NOT BETWEEN 1 AND 9007199254740990 OR o.state_snapshot ?| ARRAY['return','returns','proof']
    THEN RETURN; END IF;
    IF p_shipment IS NULL THEN
        IF o.status<>'READY_FOR_HANDOVER' OR o.revision<>p_revision OR o.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments x WHERE x.order_id=p_order)
        THEN RETURN; END IF;
        ready_state:=o.state_snapshot;
    ELSE
        SELECT x.* INTO s FROM ordering.shipments x WHERE
            (x.id,x.order_id,x.tenant_id,x.country,x.customer_identity_id,x.vendor_identity_id,x.revision,x.status)
            =(p_shipment,p_order,p_tenant,p_country::char(2),p_customer,p_vendor,p_revision,'READY_FOR_HANDOVER') FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(o.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN RETURN; END IF;
        IF jsonb_array_length(o.state_snapshot->'shipments') NOT BETWEEN 2 AND 250
            OR (SELECT count(*) FROM jsonb_array_elements(o.state_snapshot->'shipments') x WHERE x=s.state_snapshot)<>1
            OR EXISTS (SELECT 1 FROM ordering.shipments x WHERE x.order_id=p_order AND
                (x.status<>ALL(ranks||ARRAY['REJECTED','CANCELLED']) OR
                 (x.tenant_id,x.country,x.customer_identity_id)<>(p_tenant,p_country::char(2),p_customer)))
        THEN RETURN; END IF;
        SELECT ranks[min(array_position(ranks,CASE WHEN x.id=p_shipment THEN 'DELIVERED_PENDING_CONFIRMATION' ELSE x.status END))]
            INTO expected_status FROM ordering.shipments x WHERE x.order_id=p_order;
        ready_state:=s.state_snapshot;
    END IF;
    IF ordering.carrier_ready_state_sha256(o.checkout_snapshot,ready_state)<>witness.ready_state_sha256
        OR jsonb_typeof(ready_state->'timeline') IS DISTINCT FROM 'array' THEN RETURN; END IF;
    SELECT c.* INTO captured FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,p_customer,witness.payment_id,
        witness.checkout_reference,witness.payment_method,witness.captured_minor,witness.currency) c;
    IF NOT FOUND OR captured.capture_sha256<>witness.capture_sha256 THEN RETURN; END IF;
    stamp:=clock_timestamp();
    IF stamp<witness.attested_at OR stamp<witness.occurred_at OR stamp<o.updated_at
        OR (p_shipment IS NOT NULL AND stamp<s.updated_at)
    THEN RETURN; END IF;

    INSERT INTO ordering.carrier_delivery_acknowledgments(binding_id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,authority_id,generation_id,approval_id,event_id,authorization_sha256,body_sha256,proof_sha256,
        original_revision,resulting_order_revision,resulting_order_status,checkout_sha256,timeline_sha256,sibling_state_sha256,
        occurred_at,acknowledged_at)
        VALUES(p_binding,p_tenant,p_country,p_customer,p_vendor,p_order,p_shipment,witness.authority_id,witness.generation_id,
            witness.approval_id,p_event,witness.authorization_sha256,witness.body_sha256,witness.proof_sha256,p_revision,o.revision+1,
            expected_status,ordering.carrier_ack_json_sha256(o.checkout_snapshot),ordering.carrier_ack_json_sha256(ready_state->'timeline'),
            ordering.carrier_ack_siblings_sha256(p_order,p_shipment),witness.occurred_at,stamp);
    RETURN QUERY SELECT witness.authority_id,witness.generation_id,o.revision+1,p_revision+1,stamp,false;
END $$;
REVOKE ALL ON FUNCTION ordering.prepare_carrier_delivery_ack(uuid,text,uuid,uuid,uuid,uuid,uuid,text,bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.prepare_carrier_delivery_ack(uuid,text,uuid,uuid,uuid,uuid,uuid,text,bigint) TO planext4u_ordering_runtime;
RESET ROLE;
