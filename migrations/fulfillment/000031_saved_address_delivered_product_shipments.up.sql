SET ROLE planext4u_fulfillment_owner;

-- The set verifier fences the order and verifies exact sibling membership.
-- Keep the original singleton verifier and its previously issued digests.
CREATE FUNCTION fulfillment.saved_address_delivered_product_shipment_fingerprint(
    p_tenant uuid,p_country text,p_customer uuid,p_vendor uuid,p_order uuid,p_shipment uuid,p_photo uuid,p_event uuid,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    task_ref uuid;
    result text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR (p_country IN ('IN','NG')) IS NOT TRUE
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>
           ALL(ARRAY[p_tenant,p_customer,p_vendor,p_order,p_shipment,p_photo,p_event])) IS NOT TRUE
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
        AND d.order_type='PRODUCT' AND d.shipment_id=p_shipment
    LIMIT 1 FOR UPDATE NOWAIT;
    IF task_ref IS NULL OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||task_ref::text,0))
    THEN RETURN NULL; END IF;

    SELECT encode(sha256(convert_to(jsonb_build_array('delivered-standard-product-shipment-v2',d.id,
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
        AND d.order_type='PRODUCT' AND d.shipment_id=p_shipment AND d.status='DELIVERED' AND d.revision>0
        AND d.assigned_rider_identity_id<>'00000000-0000-0000-0000-000000000000'::uuid
        AND NOT EXISTS (SELECT 1 FROM fulfillment.qcommerce_task_routes r WHERE r.task_id=d.id)
        AND d.pod_blurred_asset_id=p_photo
        AND COALESCE(d.cod_amount_minor,0)=0 AND d.cash_collected=false
        AND isfinite(d.accepted_at) AND isfinite(d.picked_up_at) AND isfinite(d.delivered_at) AND isfinite(d.updated_at)
        AND d.accepted_at<=d.picked_up_at AND d.picked_up_at<=d.delivered_at AND d.delivered_at=d.updated_at
        AND d.delivered_at<=p_cutoff AND history.event_count BETWEEN 3 AND 250 AND history.assigned AND history.picked_up
        AND ack.id=p_event AND ack.payload->>'status'='DELIVERED' AND ack.payload->>'rider_id'=d.assigned_rider_identity_id::text
        AND ack.payload->>'photo_asset_id'=p_photo::text
        AND ack.payload->>'signature_asset_id' IS NOT DISTINCT FROM d.pod_signature_asset_id::text
        AND ack.created_at=d.delivered_at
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
EXCEPTION WHEN lock_not_available THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_delivered_product_shipment_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz) FROM PUBLIC;

CREATE FUNCTION fulfillment.saved_address_delivered_product_shipments_fingerprint(
    p_tenant uuid,p_country text,p_customer uuid,p_order uuid,p_shipments jsonb,p_cutoff timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    expected integer;
    actual integer;
    source record;
    digest text;
    closure jsonb:='[]';
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
       OR (p_country IN ('IN','NG')) IS NOT TRUE
       OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_customer,p_order])) IS NOT TRUE
       OR (isfinite(p_cutoff) AND p_cutoff<=clock_timestamp()) IS NOT TRUE
       OR jsonb_typeof(p_shipments) IS DISTINCT FROM 'array'
    THEN RETURN NULL; END IF;
    expected:=jsonb_array_length(p_shipments);
    IF expected NOT BETWEEN 2 AND 250 OR NOT pg_try_advisory_xact_lock(
        hashtextextended('saved-address-delivery:'||p_tenant::text||':'||p_country||':'||p_order::text,0))
    THEN RETURN NULL; END IF;

    SELECT count(*) INTO actual FROM (SELECT 1 FROM fulfillment.delivery_tasks d
        WHERE d.tenant_id=p_tenant AND d.country=p_country::char(2) AND d.order_id=p_order AND d.order_type='PRODUCT'
        LIMIT 251) tasks;
    IF actual<>expected THEN RETURN NULL; END IF;

    FOR source IN SELECT fulfillment.private_delivery_media_uuid(e->'shipment_id') AS shipment_id,
            fulfillment.private_delivery_media_uuid(e->'vendor_id') AS vendor_id,
            fulfillment.private_delivery_media_uuid(e->'photo_id') AS photo_id,
            fulfillment.private_delivery_media_uuid(e->'delivery_event_id') AS event_id,
            CASE WHEN jsonb_typeof(e)='object'
                THEN e-ARRAY['shipment_id','vendor_id','photo_id','delivery_event_id']='{}'::jsonb END AS exact_fields
        FROM jsonb_array_elements(p_shipments) AS e ORDER BY shipment_id
    LOOP
        IF source.exact_fields IS NOT TRUE OR source.shipment_id IS NULL OR source.vendor_id IS NULL
            OR source.photo_id IS NULL OR source.event_id IS NULL
            OR EXISTS (SELECT 1 FROM jsonb_array_elements(closure) AS prior
                WHERE prior->>0=source.shipment_id::text OR prior->>1=source.vendor_id::text
                   OR prior->>2=source.photo_id::text OR prior->>3=source.event_id::text)
        THEN RETURN NULL; END IF;
        digest:=fulfillment.saved_address_delivered_product_shipment_fingerprint(p_tenant,p_country,p_customer,
            source.vendor_id,p_order,source.shipment_id,source.photo_id,source.event_id,p_cutoff);
        IF digest IS NULL THEN RETURN NULL; END IF;
        closure:=closure||jsonb_build_array(jsonb_build_array(source.shipment_id,source.vendor_id,source.photo_id,source.event_id,digest));
    END LOOP;
    RETURN encode(sha256(convert_to(jsonb_build_array('delivered-standard-product-shipments-v1',p_tenant,p_country,
        p_customer,p_order,closure)::text,'UTF8')),'hex');
END $$;
REVOKE ALL ON FUNCTION fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)
    TO planext4u_commerce_owner;
COMMENT ON FUNCTION fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz)
    IS 'Exact closed platform-rider task set for a standard multi-merchant Product order, including acknowledged scoped POD history.';
RESET ROLE;
