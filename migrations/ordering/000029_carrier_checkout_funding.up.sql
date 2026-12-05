SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.verify_carrier_product_funding(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_payment uuid,
    p_reference text,p_method text,p_amount bigint,p_currency text
) RETURNS TABLE(state text,capture_sha256 text,funding_version text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE snapshot jsonb; proof text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order,p_payment])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN RETURN; END IF;
    SELECT o.checkout_snapshot INTO snapshot FROM ordering.orders o
        WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)=(p_order,p_tenant,p_country::char(2),p_customer)
        FOR UPDATE NOWAIT;
    IF NOT FOUND OR (snapshot->>'payment_id'=p_payment::text AND snapshot->>'payment_method'=p_method
        AND snapshot->>'checkout_reference'=p_reference
        AND ordering.saved_address_shipment_minor(snapshot->'total',p_currency)=p_amount
        AND p_currency=CASE p_country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END) IS NOT TRUE THEN RETURN; END IF;
    IF NOT snapshot?'cash_tender' AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',p_currency)=0 THEN
        -- Preserve every original hosted-only binding digest across this upgrade.
        RETURN QUERY SELECT c.state,c.capture_sha256,'hosted-capture-v1'::text
            FROM payment.verify_carrier_prepaid_product_capture(p_tenant,p_country,p_customer,p_payment,
                p_reference,p_method,p_amount,p_currency) c;
        RETURN;
    END IF;
    proof:=commerce.verify_carrier_checkout_funding(p_tenant,p_country,p_customer,p_order,snapshot);
    IF proof IS NOT NULL THEN RETURN QUERY SELECT 'CAPTURED'::text,proof,'checkout-tender-v1'::text; END IF;
EXCEPTION WHEN lock_not_available THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.verify_carrier_product_funding(uuid,text,uuid,uuid,uuid,text,text,bigint,text)
    TO planext4u_fulfillment_owner;
CREATE OR REPLACE FUNCTION ordering.verify_carrier_product_custody(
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
    source_method:=snapshot->>'payment_method';
    source_minor:=ordering.saved_address_shipment_minor(snapshot->'total',source_currency);
    source_payment:=snapshot->>'payment_id';
    source_reference:=snapshot->>'checkout_reference';
    IF (original.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND original.state_snapshot->>'id'=p_order::text AND original.state_snapshot->>'status'=original.status
        AND original.state_snapshot->'revision'=to_jsonb(original.revision) AND original.state_snapshot->'snapshot'=snapshot
        AND NOT (original.state_snapshot ?| ARRAY['return','returns','proof'])
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT snapshot?'qcommerce_route'
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',source_currency) BETWEEN 0 AND 9007199254740991
        AND ((source_minor=0 AND source_method='WALLET') OR (source_minor BETWEEN 1 AND 9007199254740991
            AND source_method=CASE p_country WHEN 'IN' THEN 'RAZORPAY' ELSE 'PAYSTACK' END))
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
            AND NOT (shipment.state_snapshot ?| ARRAY['proof','refund_state'])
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

CREATE OR REPLACE FUNCTION ordering.guard_carrier_consignment_evidence_reservation() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    source ordering.orders%ROWTYPE;
    part ordering.shipments%ROWTYPE;
    snapshot jsonb;
    currency text;
    method text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' THEN
        RAISE check_violation USING MESSAGE='carrier evidence reservation requires current source rows';
    END IF;
    SELECT o.* INTO source FROM ordering.orders o WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)
        =(NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id) FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RAISE check_violation USING MESSAGE='carrier evidence order scope does not match'; END IF;
    snapshot:=source.checkout_snapshot;
    currency:=CASE NEW.country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END;
    method:=snapshot->>'payment_method';
    IF (source.status IN ('PLACED','ACCEPTED','PACKING','READY_FOR_HANDOVER')
        AND source.state_snapshot->>'id'=NEW.order_id::text AND source.state_snapshot->>'status'=source.status
        AND source.state_snapshot->'revision'=to_jsonb(source.revision) AND source.state_snapshot->'snapshot'=snapshot
        AND NOT (source.state_snapshot ?| ARRAY['return','returns','proof'])
        AND (NOT snapshot?'fulfillment_mode' OR snapshot->>'fulfillment_mode'='STANDARD')
        AND NOT snapshot?'qcommerce_route'
        AND ordering.saved_address_shipment_minor(snapshot->'wallet_applied',currency) BETWEEN 0 AND 9007199254740991
        AND ((ordering.saved_address_shipment_minor(snapshot->'total',currency)=0 AND method='WALLET')
            OR (ordering.saved_address_shipment_minor(snapshot->'total',currency) BETWEEN 1 AND 9007199254740991
                AND method=CASE NEW.country WHEN 'IN' THEN 'RAZORPAY' WHEN 'NG' THEN 'PAYSTACK' END))
        AND snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND snapshot->>'payment_id'<>'00000000-0000-0000-0000-000000000000'
        AND snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
        AND jsonb_typeof(snapshot->'lines')='array') IS NOT TRUE
    THEN RAISE check_violation USING MESSAGE='carrier evidence requires a standard funded checkout source'; END IF;
    IF jsonb_array_length(snapshot->'lines') NOT BETWEEN 1 AND 250 THEN
        RAISE check_violation USING MESSAGE='carrier evidence checkout source is out of bounds';
    END IF;

    IF NEW.shipment_id IS NULL THEN
        IF source.status<>'READY_FOR_HANDOVER' OR source.revision<>NEW.ordering_revision OR source.state_snapshot?'shipments'
            OR EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=NEW.order_id)
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(snapshot->'lines') l WHERE l->>'vendor_id' IS DISTINCT FROM NEW.vendor_identity_id::text)
        THEN RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant order'; END IF;
    ELSE
        SELECT s.* INTO part FROM ordering.shipments s WHERE
            (s.id,s.order_id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.revision,s.status)
            =(NEW.shipment_id,NEW.order_id,NEW.tenant_id,NEW.country::char(2),NEW.customer_identity_id,
              NEW.vendor_identity_id,NEW.ordering_revision,'READY_FOR_HANDOVER') FOR UPDATE NOWAIT;
        IF NOT FOUND OR jsonb_typeof(source.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN
            RAISE check_violation USING MESSAGE='carrier evidence does not identify the current merchant shipment';
        END IF;
        IF (jsonb_array_length(source.state_snapshot->'shipments') BETWEEN 2 AND 250
            AND part.state_snapshot->>'id'=NEW.shipment_id::text AND part.state_snapshot->>'vendor_id'=NEW.vendor_identity_id::text
            AND part.state_snapshot->>'status'='READY_FOR_HANDOVER' AND part.state_snapshot->'revision'=to_jsonb(NEW.ordering_revision)
            AND NOT (part.state_snapshot ?| ARRAY['proof','refund_state'])
            AND part.state_snapshot->'lines'=(SELECT jsonb_agg(line ORDER BY ordinal)
                FROM jsonb_array_elements(snapshot->'lines') WITH ORDINALITY AS owned(line,ordinal)
                WHERE line->>'vendor_id'=NEW.vendor_identity_id::text)
            AND (SELECT count(*)=1 FROM jsonb_array_elements(source.state_snapshot->'shipments') e WHERE e=part.state_snapshot)) IS NOT TRUE
        THEN RAISE check_violation USING MESSAGE='carrier evidence shipment snapshot does not match'; END IF;
    END IF;
    NEW.id:=gen_random_uuid();
    NEW.reserved_at:=clock_timestamp();
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION ordering.issue_current_carrier_consignment(
    p_tenant uuid,p_country text,p_order uuid,p_change text,p_requester uuid,p_approver uuid
) RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    terms jsonb;
    customer uuid;
    vendor uuid;
    shipment uuid;
    revision bigint;
    authority text;
    generation uuid;
    consignment text;
    provider_record text;
    verification_key text;
    observation record;
    source record;
    reserved uuid;
    approval uuid;
    approved_at timestamptz;
BEGIN
    terms:=admin.current_carrier_consignment_decision(p_tenant,p_country,p_order,p_change,p_requester,p_approver);
    IF terms IS NULL THEN
        RAISE insufficient_privilege USING MESSAGE='current independent carrier decision is required';
    END IF;
    customer:=(terms->>'customer_id')::uuid;
    vendor:=(terms->>'vendor_id')::uuid;
    shipment:=NULLIF(terms->>'shipment_id','')::uuid;
    revision:=(terms->>'ordering_revision')::bigint;
    authority:=terms->>'authority_id';
    generation:=(terms->>'generation_id')::uuid;
    consignment:=terms->>'consignment_reference';
    provider_record:=terms->>'provider_record_sha256';
    verification_key:=terms->>'verification_key_sha256';

    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,vendor) THEN
        RAISE no_data_found USING MESSAGE='current carrier vendor authority is required';
    END IF;
    SELECT o.* INTO observation FROM ordering.lock_verified_carrier_consignment_observation(NULL,p_tenant,p_country,
        customer,vendor,p_order,shipment,revision,authority,generation,consignment,provider_record,verification_key) o;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='current verified carrier observation is required';
    END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN
        RAISE serialization_failure USING MESSAGE='carrier order source is busy';
    END IF;

    INSERT INTO ordering.carrier_consignment_evidence_reservations(tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,evidence_reference,
        provider_record_sha256,attestation_sha256,verification_key_sha256,issued_at,expires_at,verified_observation_id)
    VALUES(p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,
        observation.evidence_reference,provider_record,observation.attestation_sha256,verification_key,
        observation.issued_at,observation.expires_at,observation.observation_id)
    RETURNING id INTO reserved;
    approval:=gen_random_uuid();
    approved_at:=clock_timestamp();
    IF approved_at>=observation.expires_at THEN
        RAISE no_data_found USING MESSAGE='carrier observation expired before approval';
    END IF;
    INSERT INTO ordering.carrier_product_custody_authorizations(id,tenant_id,country,customer_identity_id,vendor_identity_id,
        order_id,shipment_id,ordering_revision,authority_id,generation_id,consignment_reference,approved_by,attestation_sha256,approved_at,expires_at)
    VALUES(approval,p_tenant,p_country,customer,vendor,p_order,shipment,revision,authority,generation,consignment,p_approver,
        observation.attestation_sha256,approved_at,observation.expires_at);
    INSERT INTO ordering.carrier_consignment_governance_receipts(change_id,reservation_id,approval_id,requested_by,approved_by)
    VALUES(p_change,reserved,approval,p_requester,p_approver);

    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,customer,vendor,p_order,shipment,
        revision,authority,generation,consignment) p WHERE p.approval_id=approval;
    IF NOT FOUND THEN
        RAISE no_data_found USING MESSAGE='exact current carrier checkout source is required';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM ordering.verify_carrier_product_funding(p_tenant,p_country,customer,p_order,source.payment_id,
            source.checkout_reference,source.method,source.total_minor,source.currency)
    ) THEN
        RAISE no_data_found USING MESSAGE='exact settled carrier checkout funding is required';
    END IF;
    RETURN approval;
END $$;

CREATE OR REPLACE FUNCTION ordering.prepare_carrier_delivery_ack(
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
    SELECT c.* INTO captured FROM ordering.verify_carrier_product_funding(p_tenant,p_country,p_customer,p_order,witness.payment_id,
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

CREATE OR REPLACE FUNCTION ordering.read_vendor_carrier_handoff(
    p_tenant uuid,p_country text,p_vendor uuid,p_order uuid,p_shipment uuid,p_revision bigint
) RETURNS TABLE(approval_id uuid,expires_at timestamptz,binding_id uuid,bound_at timestamptz,authority_id text,generation_id uuid)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    bound record;
    source record;
BEGIN
    IF NOT supply.lock_approved_carrier_vendor(p_tenant,p_country,p_vendor) THEN RETURN; END IF;
    SELECT a.* INTO approved
    FROM ordering.carrier_product_custody_authorizations a
    JOIN ordering.carrier_consignment_governance_receipts g ON g.approval_id=a.id
    JOIN ordering.carrier_consignment_evidence_reservations r ON r.id=g.reservation_id
    JOIN ordering.carrier_consignment_verified_observations v ON v.id=r.verified_observation_id
    WHERE (a.tenant_id,a.country,a.vendor_identity_id,a.order_id,a.ordering_revision)=(p_tenant,p_country,p_vendor,p_order,p_revision)
      AND a.shipment_id IS NOT DISTINCT FROM p_shipment;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT fulfillment.carrier_product_generation_active(p_tenant,p_country,approved.authority_id,approved.generation_id)
    THEN RETURN; END IF;
    SELECT b.* INTO bound FROM fulfillment.read_vendor_carrier_binding(p_tenant,p_country,p_vendor,p_order,p_shipment,p_revision,approved.id) b;
    IF FOUND THEN
        RETURN QUERY SELECT approved.id,approved.expires_at,bound.binding_id,bound.bound_at,approved.authority_id,approved.generation_id;
        RETURN;
    END IF;
    SELECT p.* INTO source FROM ordering.lock_verified_carrier_binding_source(p_tenant,p_country,approved.customer_identity_id,p_vendor,p_order,
        p_shipment,p_revision,approved.authority_id,approved.generation_id,approved.consignment_reference) p WHERE p.approval_id=approved.id;
    IF NOT FOUND THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM ordering.verify_carrier_product_funding(p_tenant,p_country,approved.customer_identity_id,p_order,
        source.payment_id,source.checkout_reference,source.method,source.total_minor,source.currency)) THEN RETURN; END IF;
    RETURN QUERY SELECT approved.id,approved.expires_at,NULL::uuid,NULL::timestamptz,approved.authority_id,approved.generation_id;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE serialization_failure USING MESSAGE='carrier handoff source is busy';
END $$;

CREATE FUNCTION ordering.carrier_checkout_funding_ready() RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN COALESCE(has_function_privilege(to_regprocedure('commerce.verify_carrier_checkout_funding(uuid,text,uuid,uuid,jsonb)'),'EXECUTE')
        AND commerce.carrier_checkout_funding_ready(),false);
EXCEPTION WHEN undefined_function OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION ordering.carrier_checkout_funding_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.carrier_checkout_funding_ready() TO planext4u_fulfillment_owner,planext4u_admin_runtime;

RESET ROLE;
