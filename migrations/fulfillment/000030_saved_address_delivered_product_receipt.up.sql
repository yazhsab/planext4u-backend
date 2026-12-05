SET ROLE planext4u_fulfillment_owner;

ALTER TABLE fulfillment.delivery_tasks ENABLE ALWAYS TRIGGER saved_address_delivery_write_fence;

CREATE FUNCTION fulfillment.saved_address_delivered_product_fingerprint(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_photo uuid,p_event uuid,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    task_ref uuid;
    result text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR (p_country IN ('IN','NG')) IS NOT TRUE
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>
           ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_photo,p_event])) IS NOT TRUE
       OR p_shipment IS NOT DISTINCT FROM '00000000-0000-0000-0000-000000000000'::uuid
       OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
       OR NOT EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed)
       OR NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid='fulfillment.delivery_tasks'::regclass
           AND tgname='saved_address_delivery_write_fence' AND tgenabled='A')
    THEN RETURN NULL; END IF;

    -- First fence new product tasks in the order, then fence all mutations to
    -- this task's existing outbox through the existing exact task lock.
    IF NOT pg_try_advisory_xact_lock(hashtextextended('saved-address-delivery:'||p_tenant::text||':'||p_country||':'||p_order::text,0))
    THEN RETURN NULL; END IF;
    SELECT d.id INTO task_ref FROM fulfillment.delivery_tasks d
    WHERE d.tenant_id=p_tenant AND d.country=p_country::char(2) AND d.order_id=p_order
        AND d.order_type='PRODUCT' AND d.shipment_id IS NOT DISTINCT FROM p_shipment
    LIMIT 1;
    IF task_ref IS NULL OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||task_ref::text,0))
    THEN RETURN NULL; END IF;

    SELECT encode(sha256(convert_to(jsonb_build_array('delivered-product-shipment-v1',d.id,
        d.tenant_id,d.country,d.order_id,d.shipment_id,d.assigned_rider_identity_id,d.revision,
        d.pod_blurred_asset_id,d.pod_signature_asset_id,extract(epoch FROM d.accepted_at),
        extract(epoch FROM d.picked_up_at),extract(epoch FROM d.delivered_at),
        extract(epoch FROM d.updated_at),history.events)::text,'UTF8')),'hex')
    INTO result
    FROM fulfillment.delivery_tasks d
    JOIN fulfillment.delivery_sync_outbox ack ON ack.task_id=d.id AND ack.task_revision=d.revision
    CROSS JOIN LATERAL (
        SELECT count(*) AS event_count,jsonb_agg(jsonb_build_array(e.id,e.payload,
            extract(epoch FROM e.created_at),extract(epoch FROM e.completed_at)) ORDER BY e.task_revision) AS events,
            bool_or(e.payload->>'status'='ASSIGNED' AND e.created_at=d.accepted_at
                AND e.payload->>'rider_id'=d.assigned_rider_identity_id::text) AS assigned,
            bool_or(e.payload->>'status'='PICKED_UP' AND e.created_at=d.picked_up_at
                AND e.payload->>'rider_id'=d.assigned_rider_identity_id::text) AS picked_up
        FROM (SELECT * FROM fulfillment.delivery_sync_outbox WHERE task_id=d.id ORDER BY task_revision LIMIT 251) e
    ) history
    WHERE d.id=task_ref AND d.tenant_id=p_tenant AND d.country=p_country::char(2) AND d.order_id=p_order
        AND d.order_type='PRODUCT' AND d.shipment_id IS NOT DISTINCT FROM p_shipment AND d.status='DELIVERED' AND d.revision>0
        AND d.assigned_rider_identity_id<>'00000000-0000-0000-0000-000000000000'::uuid
        AND d.pod_blurred_asset_id=p_photo AND COALESCE(d.cod_amount_minor,0)=0 AND d.cash_collected=false
        AND isfinite(d.accepted_at) AND isfinite(d.picked_up_at) AND isfinite(d.delivered_at) AND isfinite(d.updated_at)
        AND d.accepted_at<=d.picked_up_at AND d.picked_up_at<=d.delivered_at AND d.delivered_at=d.updated_at
        AND d.delivered_at<=p_cutoff AND history.event_count BETWEEN 3 AND 250 AND history.assigned AND history.picked_up
        AND ack.id=p_event AND ack.payload->>'status'='DELIVERED' AND ack.payload->>'rider_id'=d.assigned_rider_identity_id::text
        AND ack.payload->>'photo_asset_id'=p_photo::text
        AND ack.payload->>'signature_asset_id' IS NOT DISTINCT FROM d.pod_signature_asset_id::text
        AND ack.created_at=d.delivered_at
        AND NOT EXISTS (SELECT 1 FROM fulfillment.delivery_tasks other
            WHERE other.tenant_id=d.tenant_id AND other.country=d.country AND other.order_id=d.order_id
              AND other.order_type='PRODUCT' AND other.id<>d.id)
        AND NOT EXISTS (
            SELECT 1 FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=d.id AND (
                e.tenant_id IS DISTINCT FROM d.tenant_id OR e.country IS DISTINCT FROM d.country
                OR e.completed_at IS NULL OR e.lease_token IS NOT NULL OR e.lease_until IS NOT NULL
                OR NOT isfinite(e.created_at) OR NOT isfinite(e.completed_at)
                OR e.completed_at<e.created_at OR e.completed_at>p_cutoff OR e.created_at>d.delivered_at
                OR e.task_revision NOT BETWEEN 1 AND d.revision
                OR e.payload->>'id' IS DISTINCT FROM e.id::text
                OR e.payload->>'tenant_id' IS DISTINCT FROM d.tenant_id::text
                OR e.payload->>'country' IS DISTINCT FROM d.country
                OR e.payload->>'task_id' IS DISTINCT FROM d.id::text
                OR e.payload->'revision' IS DISTINCT FROM to_jsonb(e.task_revision)
                OR e.payload->>'order_id' IS DISTINCT FROM d.order_id::text
                OR e.payload->>'order_type' IS DISTINCT FROM d.order_type
                OR e.payload->>'shipment_id' IS DISTINCT FROM d.shipment_id::text
                OR e.payload->>'customer_id' IS DISTINCT FROM p_customer::text
                OR e.payload->>'counterparty_id' IS DISTINCT FROM p_vendor::text
                OR fulfillment.private_delivery_media_uuid(e.payload->'rider_id') IS NULL
                OR COALESCE(e.payload->'cash_collected','false'::jsonb)<>'false'::jsonb
                OR (e.task_revision<d.revision AND ((e.payload->>'status' IN ('ASSIGNED','PICKED_UP')) IS NOT TRUE
                    OR e.payload?'photo_asset_id' OR e.payload?'signature_asset_id'))
                OR (e.payload?'signature_asset_id' AND fulfillment.private_delivery_media_uuid(e.payload->'signature_asset_id') IS NULL)
                OR (CASE WHEN e.payload->>'occurred_at' ~
                        '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$'
                        AND pg_input_is_valid(e.payload->>'occurred_at','timestamp with time zone')
                    THEN (e.payload->>'occurred_at')::timestamptz
                        BETWEEN e.created_at-interval '1 microsecond' AND e.created_at+interval '1 microsecond'
                    END) IS NOT TRUE
            )
        );
    RETURN result;
END $$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_delivered_product_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_delivered_product_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz)
    TO planext4u_commerce_owner;
COMMENT ON FUNCTION fulfillment.saved_address_delivered_product_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz)
    IS 'Read-only digest of one exact platform-rider Product delivery and acknowledged history before the supplied cutoff. NULL means unknown, unsupported or retained.';

RESET ROLE;
