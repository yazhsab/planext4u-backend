SET ROLE planext4u_ordering_owner;

-- This reader establishes the Ordering half of a closed carrier delivery.
-- Commerce must separately verify the signed Fulfillment and funding owners.
CREATE FUNCTION ordering.saved_address_carrier_delivery_sources(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_cutoff timestamptz
) RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
DECLARE
    original ordering.orders%ROWTYPE;
    part ordering.shipments%ROWTYPE;
    ack ordering.carrier_delivery_acknowledgments%ROWTYPE;
    approved ordering.carrier_product_custody_authorizations%ROWTYPE;
    current_state jsonb;
    ready_candidates jsonb;
    ready jsonb;
    events jsonb;
    completed_at timestamptz;
    expected integer;
    actual integer;
    sources jsonb:='[]';
    closure jsonb:='[]';
    approval_digest text;
    changing_fields text[]:=ARRAY['revision','status','allowed_actions','updated_at','timeline'];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_country IS DISTINCT FROM 'IN'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order])) IS NOT TRUE
        OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address-carrier-closure-v1',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;
    SELECT o.* INTO original FROM ordering.orders o
        WHERE (o.id,o.tenant_id,o.country,o.customer_identity_id)=(p_order,p_tenant,p_country::char(2),p_customer)
        FOR UPDATE NOWAIT;
    IF NOT FOUND OR original.status<>'COMPLETED' OR original.revision NOT BETWEEN 3 AND 10000
        OR NOT isfinite(original.created_at) OR NOT isfinite(original.updated_at)
        OR original.created_at>original.updated_at OR original.updated_at>p_cutoff
        OR (original.state_snapshot->>'id'=p_order::text AND original.state_snapshot->>'status'='COMPLETED'
            AND original.state_snapshot->'revision'=to_jsonb(original.revision)
            AND original.state_snapshot->'snapshot'=original.checkout_snapshot
            AND ordering.carrier_retained_receipt_time(original.state_snapshot->>'created_at')=original.created_at
            AND ordering.carrier_retained_receipt_time(original.state_snapshot->>'updated_at')=original.updated_at
            AND jsonb_typeof(original.state_snapshot->'timeline')='array') IS NOT TRUE
        OR original.state_snapshot ?| ARRAY['proof','return','returns','refund_state']
        OR COALESCE(original.checkout_snapshot->>'fulfillment_mode','STANDARD')<>'STANDARD'
        OR original.checkout_snapshot?'qcommerce_route'
        OR EXISTS (SELECT 1 FROM ordering.delivery_proofs p WHERE p.order_id=p_order)
        OR EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=p_order)
        OR EXISTS (SELECT 1 FROM ordering.return_compensations r WHERE r.order_id=p_order)
        OR EXISTS (SELECT 1 FROM ordering.rejection_compensations r WHERE r.order_id=p_order)
        OR EXISTS (SELECT 1 FROM ordering.cancellation_compensations r WHERE r.order_id=p_order)
        OR EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations r WHERE r.order_id=p_order)
    THEN RETURN NULL; END IF;

    -- Merchant-only changes advance the parent revision without appending a
    -- duplicate aggregate status. Match every actual event, rather than
    -- treating the parent revision as an event count.
    IF jsonb_array_length(original.state_snapshot->'timeline') NOT BETWEEN 3 AND original.revision
        OR original.state_snapshot #>> '{timeline,-1,status}' IS DISTINCT FROM 'COMPLETED'
        OR (original.state_snapshot #>> '{timeline,-1,actor}' IN ('CUSTOMER','PLATFORM')) IS NOT TRUE
        OR (SELECT count(*) FROM ordering.timeline_events t WHERE t.order_id=p_order)
            <>jsonb_array_length(original.state_snapshot->'timeline')
        OR EXISTS (
            SELECT 1 FROM (SELECT t.*,row_number() OVER (ORDER BY t.id) AS ordinal,
                    lag(t.created_at) OVER (ORDER BY t.id) AS previous_stamp
                FROM ordering.timeline_events t WHERE t.order_id=p_order) typed
            JOIN jsonb_array_elements(original.state_snapshot->'timeline') WITH ORDINALITY AS public(value,ordinal)
                ON public.ordinal=typed.ordinal
            WHERE (public.value->>'status'=typed.status AND public.value->>'actor'=typed.actor
                AND (public.value->>'reason'=typed.reason OR NOT public.value?'reason' AND COALESCE(typed.reason,'')='')
                AND ordering.carrier_retained_receipt_time(public.value->>'created_at')=typed.created_at
                AND isfinite(typed.created_at) AND typed.created_at BETWEEN COALESCE(typed.previous_stamp,original.created_at) AND p_cutoff) IS NOT TRUE
        )
    THEN RETURN NULL; END IF;
    IF original.state_snapshot?'shipments' THEN
        IF jsonb_typeof(original.state_snapshot->'shipments') IS DISTINCT FROM 'array' THEN RETURN NULL; END IF;
        expected:=jsonb_array_length(original.state_snapshot->'shipments');
        IF expected NOT BETWEEN 2 AND 250 THEN RETURN NULL; END IF;
        SELECT count(*) INTO actual FROM ordering.shipments s WHERE s.order_id=p_order;
        IF actual<>expected THEN RETURN NULL; END IF;
    ELSE
        expected:=1;
        IF EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=p_order) THEN RETURN NULL; END IF;
    END IF;
    SELECT count(*) INTO actual FROM ordering.carrier_delivery_acknowledgments a WHERE a.order_id=p_order;
    IF actual<>expected THEN RETURN NULL; END IF;

    FOR ack IN SELECT a.* FROM ordering.carrier_delivery_acknowledgments a WHERE a.order_id=p_order ORDER BY a.binding_id LOOP
        IF (ack.tenant_id,ack.country,ack.customer_identity_id)<>(p_tenant,p_country,p_customer)
            OR ack.checkout_sha256<>ordering.carrier_ack_json_sha256(original.checkout_snapshot)
            OR NOT isfinite(ack.occurred_at) OR NOT isfinite(ack.acknowledged_at)
            OR ack.occurred_at>ack.acknowledged_at OR ack.acknowledged_at>p_cutoff
            OR ack.resulting_order_revision>original.revision
            OR ack.funding_version NOT IN ('hosted-capture-v1','checkout-tender-v1','retained-funding-v1')
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(sources) s WHERE s->>'vendor_id'=ack.vendor_identity_id::text)
        THEN RETURN NULL; END IF;
        SELECT a.* INTO approved FROM ordering.carrier_product_custody_authorizations a
            WHERE (a.id,a.tenant_id,a.country,a.customer_identity_id,a.vendor_identity_id,a.order_id,a.ordering_revision,
                   a.authority_id,a.generation_id)=(ack.approval_id,p_tenant,p_country,p_customer,ack.vendor_identity_id,
                   p_order,ack.original_revision,ack.authority_id,ack.generation_id)
                AND a.shipment_id IS NOT DISTINCT FROM ack.shipment_id;
        IF NOT FOUND OR approved.approved_at>ack.occurred_at THEN RETURN NULL; END IF;
        IF ack.shipment_id IS NULL THEN
            IF expected<>1 THEN RETURN NULL; END IF;
            current_state:=original.state_snapshot;
            completed_at:=original.updated_at;
        ELSE
            IF expected=1 THEN RETURN NULL; END IF;
            SELECT s.* INTO part FROM ordering.shipments s
                WHERE (s.id,s.tenant_id,s.country,s.customer_identity_id,s.vendor_identity_id,s.order_id,s.status)
                    =(ack.shipment_id,p_tenant,p_country::char(2),p_customer,ack.vendor_identity_id,p_order,'COMPLETED')
                FOR UPDATE NOWAIT;
            IF NOT FOUND OR part.revision<>ack.original_revision+2
                OR NOT isfinite(part.created_at) OR NOT isfinite(part.updated_at)
                OR part.created_at<original.created_at OR part.created_at>part.updated_at OR part.updated_at>original.updated_at
                OR (part.state_snapshot->>'id'=part.id::text AND part.state_snapshot->>'vendor_id'=part.vendor_identity_id::text
                    AND part.state_snapshot->'revision'=to_jsonb(part.revision)
                    AND ordering.carrier_retained_receipt_time(part.state_snapshot->>'created_at')=part.created_at
                    AND ordering.carrier_retained_receipt_time(part.state_snapshot->>'updated_at')=part.updated_at
                    AND (SELECT count(*) FROM jsonb_array_elements(original.state_snapshot->'shipments') s WHERE s=part.state_snapshot)=1)
                    IS NOT TRUE
            THEN RETURN NULL; END IF;
            current_state:=part.state_snapshot;
            completed_at:=part.updated_at;
        END IF;
        events:=current_state->'timeline';
        IF (current_state->>'status'='COMPLETED' AND current_state->'revision'=to_jsonb(ack.original_revision+2)
            AND NOT (current_state ?| ARRAY['proof','refund_state','return','returns']) AND jsonb_typeof(events)='array') IS NOT TRUE
        THEN RETURN NULL; END IF;
        IF (jsonb_array_length(events)=ack.original_revision+2
            AND events #>> '{-1,status}'='COMPLETED' AND events #>> '{-1,actor}'='CUSTOMER'
            AND ordering.carrier_retained_receipt_time(events #>> '{-1,created_at}') BETWEEN ack.acknowledged_at AND completed_at
            AND events #>> '{-2,status}'='DELIVERED_PENDING_CONFIRMATION' AND events #>> '{-2,actor}'='CARRIER'
            AND events #>> '{-2,reason}'='Carrier delivery evidence verified'
            AND ordering.carrier_retained_receipt_time(events #>> '{-2,created_at}')=ack.acknowledged_at
            AND ordering.carrier_ack_json_sha256(events-(-1)-(-1))=ack.timeline_sha256) IS NOT TRUE
        THEN RETURN NULL; END IF;

        SELECT jsonb_agg(candidate.ready) INTO ready_candidates FROM ordering.idempotency_records r
        CROSS JOIN LATERAL (
            SELECT r.response_payload AS ready WHERE ack.shipment_id IS NULL
            UNION ALL
            SELECT s AS ready FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.response_payload->'shipments')='array'
                THEN r.response_payload->'shipments' ELSE '[]'::jsonb END) s WHERE ack.shipment_id IS NOT NULL
        ) candidate
        WHERE (r.tenant_id,r.country,r.customer_identity_id)=(p_tenant,p_country::char(2),p_customer)
            AND r.response_payload->>'id'=p_order::text AND r.response_payload->'snapshot'=original.checkout_snapshot
            AND isfinite(r.created_at) AND r.created_at BETWEEN original.created_at AND ack.acknowledged_at
            AND candidate.ready->>'status'='READY_FOR_HANDOVER'
            AND candidate.ready->'revision'=to_jsonb(ack.original_revision)
            AND (ack.shipment_id IS NULL OR candidate.ready->>'id'=ack.shipment_id::text)
            AND ordering.carrier_ack_json_sha256(candidate.ready->'timeline')=ack.timeline_sha256;
        IF ready_candidates IS NULL OR jsonb_array_length(ready_candidates)<>1 THEN RETURN NULL; END IF;
        ready:=ready_candidates->0;
        IF ready-changing_fields IS DISTINCT FROM current_state-changing_fields
            OR ready->'timeline' IS DISTINCT FROM events-(-1)-(-1) THEN RETURN NULL; END IF;
        approval_digest:=encode(sha256(convert_to(jsonb_build_array('carrier-product-ordering-authorization-v1',
            approved.id,p_tenant,p_country,p_customer,ack.vendor_identity_id,p_order,ack.shipment_id,ack.original_revision,
            ack.authority_id,ack.generation_id,approved.consignment_reference,approved.approved_by,approved.attestation_sha256,
            extract(epoch FROM approved.approved_at),extract(epoch FROM approved.expires_at),original.checkout_snapshot,
            CASE WHEN ack.shipment_id IS NOT NULL THEN ready END)::text,'UTF8')),'hex');
        sources:=sources||jsonb_build_array(jsonb_build_object('binding_id',ack.binding_id,'shipment_id',ack.shipment_id,
            'vendor_id',ack.vendor_identity_id,'event_id',ack.event_id,'approval_id',ack.approval_id,'original_revision',ack.original_revision,
            'authorization_sha256',ack.authorization_sha256,'body_sha256',ack.body_sha256,'proof_sha256',ack.proof_sha256,
            'occurred_at',ack.occurred_at,'funding_version',ack.funding_version,'approval_sha256',approval_digest));
        closure:=closure||jsonb_build_array(jsonb_build_array(
            jsonb_build_array(ack.binding_id,ack.tenant_id,ack.country,ack.customer_identity_id,ack.vendor_identity_id,
                ack.order_id,ack.shipment_id,ack.authority_id,ack.generation_id,ack.approval_id,ack.event_id,
                ack.authorization_sha256,ack.body_sha256,ack.proof_sha256,ack.original_revision,ack.resulting_order_revision,
                ack.resulting_order_status,ack.checkout_sha256,ack.timeline_sha256,ack.sibling_state_sha256,
                extract(epoch FROM ack.occurred_at),extract(epoch FROM ack.acknowledged_at),ack.funding_version),
            jsonb_build_array(approved.id,approved.tenant_id,approved.country,approved.customer_identity_id,
                approved.vendor_identity_id,approved.order_id,approved.shipment_id,approved.ordering_revision,
                approved.authority_id,approved.generation_id,approved.consignment_reference,approved.approved_by,
                approved.attestation_sha256,extract(epoch FROM approved.approved_at),extract(epoch FROM approved.expires_at)),
            ready,current_state));
    END LOOP;
    RETURN jsonb_build_object('deliveries',sources,'history_sha256',encode(sha256(convert_to(jsonb_build_array(
        'saved-address-carrier-ordering-v1',p_tenant,p_country,p_customer,p_order,original.checkout_snapshot,original.state_snapshot,
        extract(epoch FROM original.created_at),extract(epoch FROM original.updated_at),closure)::text,'UTF8')),'hex'));
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_carrier_delivery_sources(uuid,text,uuid,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_carrier_delivery_sources(uuid,text,uuid,uuid,timestamptz) TO planext4u_commerce_owner;

-- Retained closure for mixed platform-Rider and carrier purchase histories.
CREATE FUNCTION ordering.saved_address_carrier_product_history(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog SET TimeZone='UTC' AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR p_country IS DISTINCT FROM 'IN'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('saved-address-carrier-closure-v1',0))
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_subject])) IS NOT TRUE
        OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0))
    THEN RETURN NULL; END IF;

    RETURN (
        WITH orders AS MATERIALIZED (
            SELECT * FROM ordering.orders WHERE tenant_id=p_tenant AND country=p_country::char(2)
                AND customer_identity_id=p_subject LIMIT 251
        ), replays AS MATERIALIZED (
            SELECT * FROM ordering.idempotency_records WHERE tenant_id=p_tenant AND country=p_country::char(2)
                AND customer_identity_id=p_subject LIMIT 501
        ), checked AS (
            SELECT o.id, o.checkout_snapshot->>'payment_id' AS payment_id,
                jsonb_build_object('order_id',o.id,'payment_id',o.checkout_snapshot->>'payment_id',
                    'method',o.checkout_snapshot->>'payment_method','reference',o.checkout_snapshot->>'checkout_reference',
                    'amount',o.checkout_snapshot->'total','subtotal',o.checkout_snapshot->'subtotal',
                    'discount',o.checkout_snapshot->'discount','tax',o.checkout_snapshot->'tax','fees',o.checkout_snapshot->'fees',
                    'wallet_applied',o.checkout_snapshot->'wallet_applied','wallet_redemption_limit',o.checkout_snapshot->'wallet_redemption_limit',
                    'wallet_point_value_minor',o.checkout_snapshot->'wallet_point_value_minor',
                    'wallet_points',line_tender.points,
                    'cash_amount',o.checkout_snapshot #> '{cash_tender,amount}',
                    'cash_debit_id',o.checkout_snapshot #>> '{cash_tender,debit_id}',
                    'carrier_deliveries',COALESCE(carrier.proof->'deliveries','[]'::jsonb),
                    'shipments',COALESCE(shipped.proof->'sources','[]'::jsonb),'address_id',o.checkout_snapshot #>> '{address,address_id}',
                    'reservation_id',o.checkout_snapshot->>'reservation_id',
                    'vendor_id',o.checkout_snapshot #>> '{lines,0,vendor_id}','photo_id',p.photo_asset_id,'delivery_event_id',ack.event_id,
                    'snapshot_sha256',encode(sha256(convert_to(o.checkout_snapshot::text,'UTF8')),'hex'),
                    'history_sha256',encode(sha256(convert_to(jsonb_build_array('closed-product-order-carrier-v1',o.state_snapshot,shipped.proof->>'sha256',carrier.proof->>'history_sha256',
                        p.policy_version,p.photo_asset_id,p.otp_verified,extract(epoch FROM p.signed_at),
                        extract(epoch FROM o.created_at),extract(epoch FROM o.updated_at),timeline.events,
                        (SELECT jsonb_agg(jsonb_build_array(r.idempotency_key,r.request_fingerprint,r.response_payload,
                            extract(epoch FROM r.created_at)) ORDER BY r.idempotency_key)
                            FROM replays r WHERE r.response_payload->>'id'=o.id::text))::text,'UTF8')),'hex')) AS source,
                (o.status='COMPLETED' AND o.state_snapshot->>'id'=o.id::text AND o.state_snapshot->>'status'=o.status
                    AND o.state_snapshot->'revision'=to_jsonb(o.revision) AND o.state_snapshot->'snapshot'=o.checkout_snapshot
                    AND NOT (o.state_snapshot ?| ARRAY['return','returns'])
                    AND COALESCE(o.checkout_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
                    AND NOT o.checkout_snapshot?'qcommerce_route'
                    AND (NOT o.checkout_snapshot?'cash_tender' OR purchased_cash.proof IS NOT NULL)
                    AND (line_tender.points=0 AND o.checkout_snapshot #> '{wallet_applied,amount_minor}'='0'::jsonb
                        OR line_tender.points>0 AND o.checkout_snapshot->>'wallet_allocation_version'='per-unit-v1')
                    AND o.checkout_snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
                    AND o.checkout_snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot->>'reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{address,address_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{lines,0,vendor_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND line_tender.line_count BETWEEN 1 AND 250 AND line_tender.valid
                    AND (carrier.proof IS NOT NULL OR NOT EXISTS (SELECT 1 FROM ordering.carrier_delivery_acknowledgments a WHERE a.order_id=o.id))
                    AND CASE WHEN carrier.proof IS NOT NULL THEN
                        NOT o.state_snapshot?'proof' AND o.state_snapshot #>> '{timeline,-1,actor}' IN ('CUSTOMER','PLATFORM')
                    WHEN shipped.proof IS NOT NULL THEN
                        shipped.proof->'wallet_points'=to_jsonb(line_tender.points)
                        AND o.state_snapshot #>> '{timeline,-1,actor}' IN ('CUSTOMER','PLATFORM')
                    ELSE NOT o.state_snapshot?'shipments'
                        AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id)
                        AND line_tender.single_vendor
                        AND o.state_snapshot #>> '{timeline,-1,actor}'='CUSTOMER'
                        AND p.policy_version='fulfillment-private-pod-v1' AND p.photo_asset_id IS NOT NULL
                        AND o.state_snapshot #>> '{proof,policy_version}'=p.policy_version
                        AND o.state_snapshot #>> '{proof,photo_asset_id}'=p.photo_asset_id::text
                        AND ack.matched=1 END
                    AND line_tender.points BETWEEN 0 AND 9007199254740991
                    AND isfinite(o.created_at) AND isfinite(o.updated_at) AND o.created_at<=o.updated_at AND o.updated_at<=p_cutoff
                    AND timeline.closed AND timeline.bounded
                    AND o.state_snapshot #>> '{timeline,-1,status}'='COMPLETED'
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.cancellation_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_compensations c WHERE c.order_id=o.id)) IS TRUE AS closed
            FROM orders o
            LEFT JOIN ordering.delivery_proofs p ON p.order_id=o.id
            CROSS JOIN LATERAL (SELECT CASE WHEN o.status='COMPLETED' THEN
                ordering.saved_address_carrier_delivery_sources(p_tenant,p_country,p_subject,o.id,p_cutoff) END AS proof OFFSET 0) carrier
            CROSS JOIN LATERAL (SELECT CASE WHEN o.status='COMPLETED' AND o.checkout_snapshot?'cash_tender'
                THEN ordering.saved_address_cash_shipment_tender(o.checkout_snapshot) END AS proof OFFSET 0) purchased_cash
            CROSS JOIN LATERAL (SELECT CASE WHEN o.status='COMPLETED' AND carrier.proof IS NULL AND o.state_snapshot?'shipments' THEN
                CASE WHEN o.checkout_snapshot?'cash_tender' THEN
                    ordering.saved_address_standard_cash_product_shipments(ROW(o.*)::ordering.orders,p_cutoff,purchased_cash.proof)
                ELSE ordering.saved_address_standard_product_shipments(ROW(o.*)::ordering.orders,p_cutoff) END
                END AS proof OFFSET 0) shipped
            CROSS JOIN LATERAL (
                SELECT count(*) AS line_count,sum(points) AS points,
                    bool_and((item.value->>'vendor_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                        AND points BETWEEN 0 AND 9007199254740991) IS TRUE) AS valid,
                    bool_and((item.value->>'vendor_id'=o.checkout_snapshot #>> '{lines,0,vendor_id}') IS TRUE) AS single_vendor
                FROM (SELECT value,CASE WHEN NOT value?'wallet_points' THEN 0::bigint
                    WHEN jsonb_typeof(value->'wallet_points')='number' AND pg_input_is_valid(value->>'wallet_points','bigint')
                        THEN (value->>'wallet_points')::bigint END AS points
                    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(o.checkout_snapshot->'lines')='array'
                        THEN o.checkout_snapshot->'lines' ELSE '[]'::jsonb END) LIMIT 251) item
            ) line_tender
            CROSS JOIN LATERAL (
                SELECT count(*) AS matched,min(substring(r.idempotency_key FROM
                    '^delivery-sync-([a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12})-OUT_FOR_DELIVERY$')) AS event_id
                FROM replays r WHERE r.response_payload->>'id'=o.id::text
                    AND r.idempotency_key ~ '^delivery-sync-[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}-OUT_FOR_DELIVERY$'
                    AND r.response_payload->>'status'='DELIVERED_PENDING_CONFIRMATION'
                    AND r.response_payload #>> '{proof,policy_version}'=p.policy_version
                    AND r.response_payload #>> '{proof,photo_asset_id}'=p.photo_asset_id::text
            ) ack
            CROSS JOIN LATERAL (
                SELECT count(*)<=250 AND bool_and(isfinite(t.created_at) AND t.created_at<=p_cutoff) AS bounded,
                    count(*) FILTER (WHERE t.status='COMPLETED'
                        AND t.actor=CASE WHEN shipped.proof IS NULL AND carrier.proof IS NULL THEN 'CUSTOMER'
                            ELSE o.state_snapshot #>> '{timeline,-1,actor}' END)=1 AS closed,
                    jsonb_agg(jsonb_build_array(t.status,t.actor,t.reason,extract(epoch FROM t.created_at)) ORDER BY t.id) AS events
                FROM (SELECT * FROM ordering.timeline_events WHERE order_id=o.id ORDER BY id LIMIT 251) t
            ) timeline
        )
        SELECT CASE WHEN count(*)<=250 AND COALESCE(bool_and(closed),true) AND count(DISTINCT payment_id)=count(*)
            AND (SELECT count(*) FROM replays)<=500
            AND NOT EXISTS (SELECT 1 FROM replays r WHERE NOT isfinite(r.created_at) OR r.created_at>p_cutoff
                OR NOT EXISTS (SELECT 1 FROM orders o WHERE o.id::text=r.response_payload->>'id'
                    AND o.checkout_snapshot=r.response_payload->'snapshot'))
            THEN COALESCE(jsonb_agg(source ORDER BY id),'[]'::jsonb) END
        FROM checked
    );
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_carrier_product_history(uuid,text,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_carrier_product_history(uuid,text,uuid,timestamptz) TO planext4u_commerce_owner;

CREATE OR REPLACE FUNCTION ordering.saved_address_closed_purchase_links(p_tenant uuid,p_country text,p_subject uuid)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL OR p_country IS NULL OR p_subject IS NULL
        OR NOT pg_try_advisory_xact_lock(hashtextextended('franchise:'||p_tenant::text||':'||p_country,0)) THEN RETURN NULL; END IF;
    RETURN (
        WITH orders AS MATERIALIZED (
            SELECT id,status,checkout_snapshot FROM ordering.orders
            WHERE tenant_id=p_tenant AND country=p_country AND customer_identity_id=p_subject LIMIT 251
        ), checked AS (
            SELECT o.id,o.checkout_snapshot->>'payment_id' AS payment_id,
                (o.status='COMPLETED'
                AND COALESCE(o.checkout_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
                AND NOT o.checkout_snapshot ? 'qcommerce_route'
                AND o.checkout_snapshot->>'payment_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                AND o.checkout_snapshot #>> '{address,address_id}' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                AND EXISTS (SELECT 1 FROM ordering.timeline_events t WHERE t.order_id=o.id AND t.status='COMPLETED')
                AND (carrier.proof IS NOT NULL OR (
                    (EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id)
                    OR EXISTS (SELECT 1 FROM ordering.delivery_proofs p WHERE p.order_id=o.id AND (p.otp_verified OR p.photo_asset_id IS NOT NULL)))
                AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id AND (
                    s.tenant_id<>p_tenant OR s.country<>p_country OR s.customer_identity_id<>p_subject OR s.status<>'COMPLETED'
                    OR (s.state_snapshot #>> '{proof,otp_verified}'='true' OR COALESCE(s.state_snapshot #>> '{proof,photo_asset_id}','')<>'') IS NOT TRUE
                    OR COALESCE(s.state_snapshot->>'refund_state','')<>''))))
                AND (carrier.proof IS NOT NULL OR NOT EXISTS (SELECT 1 FROM ordering.carrier_delivery_acknowledgments a WHERE a.order_id=o.id))
                AND NOT EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
                AND NOT EXISTS (SELECT 1 FROM ordering.rejection_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.cancellation_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.return_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)) IS TRUE AS closed
            FROM orders o
            CROSS JOIN LATERAL (SELECT ordering.saved_address_carrier_delivery_sources(p_tenant,p_country,p_subject,o.id,clock_timestamp()) AS proof OFFSET 0) carrier
        )
        SELECT CASE WHEN count(*) BETWEEN 1 AND 250 AND bool_and(closed)
            AND count(DISTINCT payment_id)=count(*)
            AND NOT EXISTS (SELECT 1 FROM ordering.idempotency_records r
                WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.customer_identity_id=p_subject
                  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.id::text=r.response_payload->>'id'))
            THEN jsonb_object_agg(id::text,payment_id) END
        FROM checked
    );
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_closed_purchase_links(uuid,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_closed_purchase_links(uuid,text,uuid) TO planext4u_commerce_owner;

RESET ROLE;
