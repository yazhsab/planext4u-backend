SET ROLE planext4u_ordering_owner;

-- A modern captured Product snapshot holds one per-unit allocation per
-- variant plus one fee allocation for the single merchant.
CREATE FUNCTION ordering.saved_address_cash_allocations_conserved(p_snapshot jsonb)
RETURNS boolean LANGUAGE plpgsql IMMUTABLE SET search_path=pg_catalog AS $$
DECLARE
    tender jsonb:=p_snapshot->'cash_tender';
    lines jsonb:=p_snapshot->'lines';
    units jsonb:=tender->'units';
    fee jsonb:=tender #> '{fees,0}';
    cash_minor numeric;
    fee_minor numeric;
    unit_minor numeric;
BEGIN
    IF (tender->>'allocation_version'='minor-units-v1'
        AND tender->>'debit_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
        AND p_snapshot->>'wallet_allocation_version'='per-unit-v1'
        AND tender #>> '{amount,currency}'=p_snapshot #>> '{total,currency}'
        AND jsonb_typeof(tender #> '{amount,amount_minor}')='number'
        AND tender #>> '{amount,amount_minor}' ~ '^[1-9][0-9]{0,15}$'
        AND jsonb_typeof(lines)='array' AND jsonb_typeof(units)='array'
        AND jsonb_typeof(tender->'fees')='array' AND jsonb_typeof(fee)='object') IS NOT TRUE THEN RETURN false; END IF;
    IF (jsonb_array_length(lines) BETWEEN 1 AND 250 AND jsonb_array_length(units)=jsonb_array_length(lines)
        AND jsonb_array_length(tender->'fees')=1 AND fee->>'vendor_id'=p_snapshot #>> '{lines,0,vendor_id}'
        AND jsonb_typeof(fee->'amount_minor')='number' AND fee->>'amount_minor' ~ '^(0|[1-9][0-9]{0,15})$') IS NOT TRUE
    THEN RETURN false; END IF;

    IF EXISTS (SELECT 1 FROM jsonb_array_elements(lines) line WHERE
        (line->>'variant_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
            AND jsonb_typeof(line->'quantity')='number' AND line->>'quantity' ~ '^[1-9][0-9]{0,4}$') IS NOT TRUE)
    THEN RETURN false; END IF;
    IF (SELECT sum((line->>'quantity')::int) FROM jsonb_array_elements(lines) line)>10000
        OR (SELECT count(DISTINCT line->>'variant_id') FROM jsonb_array_elements(lines) line)<>jsonb_array_length(lines)
        OR (SELECT count(DISTINCT unit->>'variant_id') FROM jsonb_array_elements(units) unit)<>jsonb_array_length(units)
        OR EXISTS (SELECT 1 FROM jsonb_array_elements(units) unit WHERE NOT EXISTS (
            SELECT 1 FROM jsonb_array_elements(lines) line WHERE unit->>'variant_id'=line->>'variant_id'
                AND CASE WHEN jsonb_typeof(unit->'amounts_minor')='array'
                    THEN jsonb_array_length(unit->'amounts_minor')=(line->>'quantity')::int END))
    THEN RETURN false; END IF;
    IF EXISTS (SELECT 1 FROM jsonb_array_elements(units) unit
        CROSS JOIN LATERAL jsonb_array_elements(unit->'amounts_minor') amount
        WHERE (jsonb_typeof(amount)='number' AND amount::text ~ '^(0|[1-9][0-9]{0,15})$') IS NOT TRUE)
    THEN RETURN false; END IF;

    cash_minor:=(tender #>> '{amount,amount_minor}')::numeric;
    fee_minor:=(fee->>'amount_minor')::numeric;
    SELECT sum(amount::text::numeric) INTO unit_minor FROM jsonb_array_elements(units) unit
        CROSS JOIN LATERAL jsonb_array_elements(unit->'amounts_minor') amount;
    RETURN (cash_minor BETWEEN 1 AND 9007199254740991 AND cash_minor=unit_minor+fee_minor) IS TRUE;
END $$;
REVOKE ALL ON FUNCTION ordering.saved_address_cash_allocations_conserved(jsonb) FROM PUBLIC;

CREATE FUNCTION ordering.saved_address_cash_product_history(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
RETURNS jsonb LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG')) IS NOT TRUE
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
                    'wallet_points',line_tender.points,'cash_amount',o.checkout_snapshot #> '{cash_tender,amount}',
                    'cash_debit_id',o.checkout_snapshot #>> '{cash_tender,debit_id}','address_id',o.checkout_snapshot #>> '{address,address_id}',
                    'reservation_id',o.checkout_snapshot->>'reservation_id',
                    'vendor_id',o.checkout_snapshot #>> '{lines,0,vendor_id}','photo_id',p.photo_asset_id,'delivery_event_id',ack.event_id,
                    'snapshot_sha256',encode(sha256(convert_to(o.checkout_snapshot::text,'UTF8')),'hex'),
                    'history_sha256',encode(sha256(convert_to(jsonb_build_array('closed-product-order-cash-v3',o.state_snapshot,
                        p.policy_version,p.photo_asset_id,p.otp_verified,extract(epoch FROM p.signed_at),
                        extract(epoch FROM o.created_at),extract(epoch FROM o.updated_at),timeline.events,
                        (SELECT jsonb_agg(jsonb_build_array(r.idempotency_key,r.request_fingerprint,r.response_payload,
                            extract(epoch FROM r.created_at)) ORDER BY r.idempotency_key)
                            FROM replays r WHERE r.response_payload->>'id'=o.id::text))::text,'UTF8')),'hex')) AS source,
                (o.status='COMPLETED' AND o.state_snapshot->>'id'=o.id::text AND o.state_snapshot->>'status'=o.status
                    AND o.state_snapshot->'revision'=to_jsonb(o.revision) AND o.state_snapshot->'snapshot'=o.checkout_snapshot
                    AND NOT (o.state_snapshot ?| ARRAY['return','returns','shipments'])
                    AND COALESCE(o.checkout_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
                    AND NOT o.checkout_snapshot?'qcommerce_route'
                    AND (NOT o.checkout_snapshot?'cash_tender' OR ordering.saved_address_cash_allocations_conserved(o.checkout_snapshot))
                    AND (line_tender.points=0 AND o.checkout_snapshot #> '{wallet_applied,amount_minor}'='0'::jsonb
                        OR line_tender.points>0 AND o.checkout_snapshot->>'wallet_allocation_version'='per-unit-v1')
                    AND o.checkout_snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
                    AND o.checkout_snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot->>'reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{address,address_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{lines,0,vendor_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND line_tender.line_count BETWEEN 1 AND 250 AND line_tender.valid
                    AND line_tender.points BETWEEN 0 AND 9007199254740991
                    AND isfinite(o.created_at) AND isfinite(o.updated_at) AND o.created_at<=o.updated_at AND o.updated_at<=p_cutoff
                    AND timeline.closed AND timeline.bounded
                    AND o.state_snapshot #>> '{timeline,-1,status}'='COMPLETED'
                    AND o.state_snapshot #>> '{timeline,-1,actor}'='CUSTOMER'
                    AND p.policy_version='fulfillment-private-pod-v1' AND p.photo_asset_id IS NOT NULL
                    AND o.state_snapshot #>> '{proof,policy_version}'=p.policy_version
                    AND o.state_snapshot #>> '{proof,photo_asset_id}'=p.photo_asset_id::text
                    AND ack.matched=1
                    AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.cancellation_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE c.order_id=o.id)
                    AND NOT EXISTS (SELECT 1 FROM ordering.return_compensations c WHERE c.order_id=o.id)) IS TRUE AS closed
            FROM orders o
            LEFT JOIN ordering.delivery_proofs p ON p.order_id=o.id
            CROSS JOIN LATERAL (
                SELECT count(*) AS line_count,sum(points) AS points,
                    bool_and((item.value->>'vendor_id'=o.checkout_snapshot #>> '{lines,0,vendor_id}'
                        AND points BETWEEN 0 AND 9007199254740991) IS TRUE) AS valid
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
                    count(*) FILTER (WHERE t.status='COMPLETED' AND t.actor='CUSTOMER')=1 AS closed,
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
REVOKE ALL ON FUNCTION ordering.saved_address_cash_product_history(uuid,text,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_cash_product_history(uuid,text,uuid,timestamptz) TO planext4u_commerce_owner;
RESET ROLE;
