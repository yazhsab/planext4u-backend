SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- This first cohort admits only an exact unshipped Product task, with
-- acknowledgment for a different photo and no signature ambiguity.
CREATE FUNCTION fulfillment.lock_unused_delivery_photo_source(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_order uuid,
    p_customer uuid,p_used_photo uuid,p_candidate uuid
) RETURNS timestamptz LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    closed_at timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country='IN' AND p_used_photo<>p_candidate
            AND '00000000-0000-0000-0000-000000000000'::uuid <>
                ALL(ARRAY[p_tenant,p_rider,p_task,p_order,p_customer,p_used_photo,p_candidate])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||p_task::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_candidate::text,0)) THEN
        RETURN NULL;
    END IF;

    -- Reuse the existing exact global locator and chronological proof: it
    -- checks both photo and signature columns in each source representation.
    closed_at:=fulfillment.private_delivery_signature_unused_after(p_tenant,p_country,p_rider,p_task,p_candidate);
    IF closed_at IS NULL OR NOT isfinite(closed_at) OR closed_at>statement_timestamp() THEN RETURN NULL; END IF;
    IF NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_tasks d JOIN fulfillment.delivery_sync_outbox e
            ON e.task_id=d.id AND e.task_revision=d.revision
        WHERE d.id=p_task AND d.tenant_id=p_tenant AND d.country=p_country AND d.assigned_rider_identity_id=p_rider
            AND d.order_id=p_order AND d.order_type='PRODUCT' AND d.shipment_id IS NULL AND d.pod_blurred_asset_id=p_used_photo
            AND e.payload->>'customer_id'=p_customer::text AND e.payload->>'photo_asset_id'=p_used_photo::text
    ) THEN RETURN NULL; END IF;
    RETURN closed_at;
END $$;

REVOKE ALL ON FUNCTION fulfillment.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid)
    TO planext4u_media_owner;
COMMENT ON FUNCTION fulfillment.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid)
    IS 'Provisional owner-only source proof with task and candidate locks. NULL means blocked or unknown; this does not admit erasure.';

RESET ROLE;
