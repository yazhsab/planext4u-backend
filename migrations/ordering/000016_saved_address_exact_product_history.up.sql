SET ROLE planext4u_ordering_owner;

CREATE FUNCTION ordering.lock_saved_address_product_source() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE tenant uuid; jurisdiction text; order_ref uuid;
BEGIN
    IF TG_TABLE_NAME='delivery_proofs' THEN
        IF TG_OP='UPDATE' AND OLD.order_id IS DISTINCT FROM NEW.order_id THEN
            RAISE check_violation USING MESSAGE='product history scope is immutable'; END IF;
        IF TG_OP='DELETE' THEN order_ref:=OLD.order_id; ELSE order_ref:=NEW.order_id; END IF;
        SELECT tenant_id,country INTO tenant,jurisdiction FROM ordering.orders WHERE id=order_ref;
    ELSE
        IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id) IS DISTINCT FROM
            (NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN RAISE check_violation USING MESSAGE='product history scope is immutable'; END IF;
        IF TG_OP='DELETE' THEN tenant:=OLD.tenant_id; jurisdiction:=OLD.country;
        ELSE tenant:=NEW.tenant_id; jurisdiction:=NEW.country; END IF;
    END IF;
    IF tenant IS NOT NULL THEN PERFORM pg_advisory_xact_lock_shared(hashtextextended('franchise:'||tenant::text||':'||jurisdiction,0)); END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION ordering.lock_saved_address_product_source() FROM PUBLIC;
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.shipments
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.delivery_proofs
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.idempotency_records
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.rejection_compensations
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.cancellation_compensations
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();
CREATE TRIGGER a_saved_address_product_scope BEFORE INSERT OR UPDATE OR DELETE ON ordering.shipment_rejection_compensations
    FOR EACH ROW EXECUTE FUNCTION ordering.lock_saved_address_product_source();

CREATE FUNCTION ordering.saved_address_exact_product_history(p_tenant uuid,p_country text,p_subject uuid,p_cutoff timestamptz)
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
                    'amount',o.checkout_snapshot->'total','address_id',o.checkout_snapshot #>> '{address,address_id}',
                    'reservation_id',o.checkout_snapshot->>'reservation_id',
                    'vendor_id',o.checkout_snapshot #>> '{lines,0,vendor_id}','photo_id',p.photo_asset_id,'delivery_event_id',ack.event_id,
                    'snapshot_sha256',encode(sha256(convert_to(o.checkout_snapshot::text,'UTF8')),'hex'),
                    'history_sha256',encode(sha256(convert_to(jsonb_build_array('closed-product-order-v1',o.state_snapshot,
                        p.policy_version,p.photo_asset_id,p.otp_verified,extract(epoch FROM p.signed_at),
                        extract(epoch FROM o.created_at),extract(epoch FROM o.updated_at),timeline.events,
                        (SELECT jsonb_agg(jsonb_build_array(r.idempotency_key,r.request_fingerprint,r.response_payload,
                            extract(epoch FROM r.created_at)) ORDER BY r.idempotency_key)
                            FROM replays r WHERE r.response_payload->>'id'=o.id::text))::text,'UTF8')),'hex')) AS source,
                (o.status='COMPLETED' AND o.state_snapshot->>'id'=o.id::text AND o.state_snapshot->>'status'=o.status
                    AND o.state_snapshot->'revision'=to_jsonb(o.revision) AND o.state_snapshot->'snapshot'=o.checkout_snapshot
                    AND NOT (o.state_snapshot ?| ARRAY['return','returns','shipments'])
                    AND COALESCE(o.checkout_snapshot->>'fulfillment_mode','') IN ('','STANDARD')
                    AND NOT (o.checkout_snapshot ?| ARRAY['qcommerce_route','cash_tender'])
                    AND o.checkout_snapshot #> '{wallet_applied,amount_minor}'='0'::jsonb
                    AND o.checkout_snapshot->>'checkout_reference' ~ '^checkout-[a-f0-9]{16}$'
                    AND o.checkout_snapshot->>'payment_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot->>'reservation_id' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{address,address_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND o.checkout_snapshot #>> '{lines,0,vendor_id}' ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$'
                    AND CASE WHEN jsonb_typeof(o.checkout_snapshot->'lines')='array' THEN
                        jsonb_array_length(o.checkout_snapshot->'lines') BETWEEN 1 AND 250
                        AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(o.checkout_snapshot->'lines') AS line
                            WHERE line->>'vendor_id' IS DISTINCT FROM o.checkout_snapshot #>> '{lines,0,vendor_id}'
                                OR COALESCE(line->'wallet_points','0'::jsonb)<>'0'::jsonb) END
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
REVOKE ALL ON FUNCTION ordering.saved_address_exact_product_history(uuid,text,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ordering.saved_address_exact_product_history(uuid,text,uuid,timestamptz) TO planext4u_commerce_owner;
RESET ROLE;
