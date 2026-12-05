SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('saved-address-carrier-closure-v1',0));
DO $$ DECLARE used boolean; BEGIN
    IF EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname='commerce' AND p.proname='saved_address_carrier_history_used' AND p.pronargs=0 AND p.prokind='f') THEN
        EXECUTE 'SELECT commerce.saved_address_carrier_history_used()' INTO used;
        IF used IS DISTINCT FROM false THEN
            RAISE check_violation USING MESSAGE='saved address carrier history requires roll-forward repair';
        END IF;
    END IF;
END $$;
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
                AND (EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id)
                    OR EXISTS (SELECT 1 FROM ordering.delivery_proofs p WHERE p.order_id=o.id AND (p.otp_verified OR p.photo_asset_id IS NOT NULL)))
                AND NOT EXISTS (SELECT 1 FROM ordering.shipments s WHERE s.order_id=o.id AND (
                    s.tenant_id<>p_tenant OR s.country<>p_country OR s.customer_identity_id<>p_subject OR s.status<>'COMPLETED'
                    OR (s.state_snapshot #>> '{proof,otp_verified}'='true' OR COALESCE(s.state_snapshot #>> '{proof,photo_asset_id}','')<>'') IS NOT TRUE
                    OR COALESCE(s.state_snapshot->>'refund_state','')<>''))
                AND NOT EXISTS (SELECT 1 FROM ordering.return_cases r WHERE r.order_id=o.id)
                AND NOT EXISTS (SELECT 1 FROM ordering.rejection_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.cancellation_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.shipment_rejection_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)
                AND NOT EXISTS (SELECT 1 FROM ordering.return_compensations c WHERE c.order_id=o.id AND c.completed_at IS NULL)) IS TRUE AS closed
            FROM orders o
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

DROP FUNCTION ordering.saved_address_carrier_product_history(uuid,text,uuid,timestamptz);
DROP FUNCTION ordering.saved_address_carrier_delivery_sources(uuid,text,uuid,uuid,timestamptz);
RESET ROLE;
