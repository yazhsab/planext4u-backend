SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- The existing writer rejects new or rebound malformed locators. Index their
-- historical forms as well so restored ambiguity blocks the terminal proof.
CREATE INDEX terminal_photo_malformed_replay ON fulfillment.idempotency_records ((1))
    WHERE (response_payload?'pod_signature_asset_id' AND
        fulfillment.private_delivery_media_uuid(response_payload->'pod_signature_asset_id') IS NULL)
       OR (response_payload?'pod_blurred_asset_id' AND
        fulfillment.private_delivery_media_uuid(response_payload->'pod_blurred_asset_id') IS NULL);
CREATE INDEX terminal_photo_malformed_outbox ON fulfillment.delivery_sync_outbox ((1))
    WHERE (payload?'signature_asset_id' AND
        fulfillment.private_delivery_media_uuid(payload->'signature_asset_id') IS NULL)
       OR (payload?'photo_asset_id' AND
        fulfillment.private_delivery_media_uuid(payload->'photo_asset_id') IS NULL);

CREATE FUNCTION fulfillment.terminal_delivery_photo_unreferenced(p_task uuid,p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid <> ALL(ARRAY[p_task,p_asset])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||p_task::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_asset::text,0)) THEN
        RETURN false;
    END IF;

    -- A closed grant need not have a delivery task. Search all retained
    -- locators regardless of tenant/country, including both evidence roles.
    RETURN NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_tasks WHERE ARRAY[pod_signature_asset_id,pod_blurred_asset_id] @> ARRAY[p_asset]
    ) AND NOT EXISTS (
        SELECT 1 FROM fulfillment.idempotency_records
        WHERE ARRAY[fulfillment.private_delivery_media_uuid(response_payload->'pod_signature_asset_id'),
                    fulfillment.private_delivery_media_uuid(response_payload->'pod_blurred_asset_id')] @> ARRAY[p_asset]
    ) AND NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_sync_outbox
        WHERE ARRAY[fulfillment.private_delivery_media_uuid(payload->'signature_asset_id'),
                    fulfillment.private_delivery_media_uuid(payload->'photo_asset_id')] @> ARRAY[p_asset]
    ) AND NOT EXISTS (
        SELECT 1 FROM fulfillment.idempotency_records
        WHERE (response_payload?'pod_signature_asset_id' AND
                fulfillment.private_delivery_media_uuid(response_payload->'pod_signature_asset_id') IS NULL)
           OR (response_payload?'pod_blurred_asset_id' AND
                fulfillment.private_delivery_media_uuid(response_payload->'pod_blurred_asset_id') IS NULL)
    ) AND NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_sync_outbox
        WHERE (payload?'signature_asset_id' AND
                fulfillment.private_delivery_media_uuid(payload->'signature_asset_id') IS NULL)
           OR (payload?'photo_asset_id' AND
                fulfillment.private_delivery_media_uuid(payload->'photo_asset_id') IS NULL)
    );
END $$;

REVOKE ALL ON FUNCTION fulfillment.terminal_delivery_photo_unreferenced(uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.terminal_delivery_photo_unreferenced(uuid,uuid) TO planext4u_media_owner;
RESET ROLE;
