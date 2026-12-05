SET ROLE planext4u_fulfillment_owner;

-- A missing optional locator is permitted. A present but malformed one is
-- denied by the proof for relevant history. Normalize old UUID spellings
-- so an exact reference cannot be missed due to its JSON representation.
CREATE FUNCTION fulfillment.private_delivery_media_uuid(p_value text)
RETURNS uuid LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
    WITH raw AS (
        SELECT lower(regexp_replace(p_value,'^[[:space:]]+|[[:space:]]+$','','g')) AS value
    ), normalized AS (
        SELECT CASE WHEN value ~ '^urn:uuid:' THEN substr(value,10)
                    WHEN value ~ '^\{[a-f0-9-]{36}\}$' THEN substr(value,2,36)
                    ELSE value END AS value FROM raw
    )
    SELECT CASE WHEN value ~ '^([a-f0-9]{32}|[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12})$'
        THEN NULLIF(value::uuid,'00000000-0000-0000-0000-000000000000'::uuid) END
    FROM normalized;
$$;
CREATE FUNCTION fulfillment.private_delivery_media_uuid(p_value jsonb)
RETURNS uuid LANGUAGE sql IMMUTABLE STRICT SET search_path=pg_catalog AS $$
    SELECT fulfillment.private_delivery_media_uuid(p_value #>> '{}') WHERE jsonb_typeof(p_value)='string';
$$;
REVOKE ALL ON FUNCTION fulfillment.private_delivery_media_uuid(text),
    fulfillment.private_delivery_media_uuid(jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.private_delivery_media_uuid(text),
    fulfillment.private_delivery_media_uuid(jsonb) TO planext4u_fulfillment_runtime;

CREATE INDEX unused_delivery_signature_live_refs ON fulfillment.delivery_tasks
    USING gin ((ARRAY[pod_signature_asset_id,pod_blurred_asset_id]));
CREATE INDEX unused_delivery_signature_replay_refs ON fulfillment.idempotency_records USING gin
    ((ARRAY[fulfillment.private_delivery_media_uuid(response_payload->'pod_signature_asset_id'),
            fulfillment.private_delivery_media_uuid(response_payload->'pod_blurred_asset_id')]));
CREATE INDEX unused_delivery_signature_outbox_refs ON fulfillment.delivery_sync_outbox USING gin
    ((ARRAY[fulfillment.private_delivery_media_uuid(payload->'signature_asset_id'),
            fulfillment.private_delivery_media_uuid(payload->'photo_asset_id')]));
CREATE INDEX unused_delivery_signature_replay_task ON fulfillment.idempotency_records
    (fulfillment.private_delivery_media_uuid(response_payload->'id'));
CREATE INDEX unused_delivery_signature_replay_operation ON fulfillment.idempotency_records
    (fulfillment.private_delivery_media_uuid(substring(operation
        from '^(?:accept|offer|reassign|task:PICKED_UP|task:DELIVERED):(.+)$')));

-- One statement snapshot proves source closure and absence of references at
-- that snapshot. It does not authorize erasure, prove Media ownership or
-- prevent a concurrent reference. Any executor must supply separate fences.
CREATE FUNCTION fulfillment.private_delivery_signature_unused_after(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid
) RETURNS timestamptz LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT greatest(d.delivered_at,d.updated_at,(
        SELECT max(e.completed_at) FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=d.id
    ))
    FROM fulfillment.delivery_tasks d
    JOIN fulfillment.delivery_sync_outbox ack ON ack.task_id=d.id AND ack.task_revision=d.revision
    WHERE current_setting('transaction_isolation')='read committed'
      AND p_country IN ('IN','NG')
      AND '00000000-0000-0000-0000-000000000000'::uuid <> ALL(ARRAY[p_tenant,p_rider,p_task,p_asset])
      AND d.id=p_task AND d.tenant_id=p_tenant AND d.country=p_country AND d.assigned_rider_identity_id=p_rider
      AND d.order_type IN ('PRODUCT','FOOD') AND d.status='DELIVERED' AND d.revision>0
      AND isfinite(d.delivered_at) AND isfinite(d.updated_at)
      AND d.delivered_at<=d.updated_at AND d.updated_at<=statement_timestamp()
      AND d.pod_blurred_asset_id<>'00000000-0000-0000-0000-000000000000'::uuid
      AND d.pod_signature_asset_id IS NULL
      AND ack.payload->>'status'='DELIVERED'
      AND ack.payload->>'rider_id'=d.assigned_rider_identity_id::text
      AND ack.payload->>'photo_asset_id'=d.pod_blurred_asset_id::text
      AND COALESCE(ack.payload->'cash_collected','false'::jsonb)=to_jsonb(d.cash_collected)
      AND ack.created_at=d.updated_at
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_sync_outbox e WHERE e.task_id=d.id AND (
            e.tenant_id IS DISTINCT FROM d.tenant_id OR e.country IS DISTINCT FROM d.country
            OR e.completed_at IS NULL OR e.lease_token IS NOT NULL OR e.lease_until IS NOT NULL
            OR NOT isfinite(e.created_at) OR NOT isfinite(e.completed_at)
            OR e.completed_at<e.created_at OR e.completed_at>statement_timestamp()
            OR e.task_revision NOT BETWEEN 1 AND d.revision
            OR e.payload->>'id' IS DISTINCT FROM e.id::text
            OR e.payload->>'tenant_id' IS DISTINCT FROM d.tenant_id::text
            OR e.payload->>'country' IS DISTINCT FROM d.country
            OR e.payload->>'task_id' IS DISTINCT FROM d.id::text
            OR e.payload->'revision' IS DISTINCT FROM to_jsonb(e.task_revision)
            OR e.payload->>'order_id' IS DISTINCT FROM d.order_id::text
            OR e.payload->>'order_type' IS DISTINCT FROM d.order_type
            OR e.payload->>'shipment_id' IS DISTINCT FROM d.shipment_id::text
            OR (e.payload->>'status' IN ('ASSIGNED','PICKED_UP','DELIVERED')) IS NOT TRUE
            OR fulfillment.private_delivery_media_uuid(e.payload->'rider_id') IS NULL
            OR fulfillment.private_delivery_media_uuid(e.payload->'customer_id') IS NULL
            OR fulfillment.private_delivery_media_uuid(e.payload->'counterparty_id') IS NULL
            OR (CASE WHEN e.payload->>'occurred_at' ~
                    '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$'
                    AND pg_input_is_valid(e.payload->>'occurred_at','timestamp with time zone')
                THEN (e.payload->>'occurred_at')::timestamptz
                    BETWEEN e.created_at-interval '1 microsecond' AND e.created_at+interval '1 microsecond'
                END) IS NOT TRUE
            OR e.payload?'signature_asset_id'
            OR ((e.payload?'photo_asset_id' OR e.payload->>'status'='DELIVERED')
                AND fulfillment.private_delivery_media_uuid(e.payload->'photo_asset_id') IS NULL)
        )
      )
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.idempotency_records r
        WHERE (fulfillment.private_delivery_media_uuid(r.response_payload->'id')=d.id
            OR fulfillment.private_delivery_media_uuid(substring(r.operation
                from '^(?:accept|offer|reassign|task:PICKED_UP|task:DELIVERED):(.+)$'))=d.id)
          AND (r.tenant_id IS DISTINCT FROM d.tenant_id OR r.country IS DISTINCT FROM d.country
            OR fulfillment.private_delivery_media_uuid(r.response_payload->'id') IS DISTINCT FROM d.id
            OR r.response_payload->>'order_id' IS DISTINCT FROM d.order_id::text
            OR r.response_payload->>'order_type' IS DISTINCT FROM d.order_type
            OR r.response_payload->>'shipment_id' IS DISTINCT FROM d.shipment_id::text
            OR (CASE WHEN jsonb_typeof(r.response_payload->'revision')='number'
                    AND pg_input_is_valid(r.response_payload->>'revision','bigint')
                THEN (r.response_payload->>'revision')::bigint BETWEEN 1 AND d.revision END) IS NOT TRUE
            OR (r.response_payload->>'status' IN ('OFFERED','ASSIGNED','PICKED_UP','DELIVERED')) IS NOT TRUE
            OR r.response_payload?'pod_signature_asset_id'
            OR (r.response_payload?'pod_blurred_asset_id'
                AND fulfillment.private_delivery_media_uuid(r.response_payload->'pod_blurred_asset_id') IS NULL)
            OR (r.response_payload->>'status'='DELIVERED' AND
                (r.response_payload->>'assigned_rider_id' IS DISTINCT FROM d.assigned_rider_identity_id::text
                OR r.response_payload->>'pod_blurred_asset_id' IS DISTINCT FROM d.pod_blurred_asset_id::text)))
      )
      -- A restored reference to this exact asset is unsafe even when it is
      -- stored in another scope or under the photo role.
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_tasks x
        WHERE ARRAY[x.pod_signature_asset_id,x.pod_blurred_asset_id] @> ARRAY[p_asset]
      )
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.idempotency_records r
        WHERE ARRAY[fulfillment.private_delivery_media_uuid(r.response_payload->'pod_signature_asset_id'),
                    fulfillment.private_delivery_media_uuid(r.response_payload->'pod_blurred_asset_id')] @> ARRAY[p_asset]
      )
      AND NOT EXISTS (
        SELECT 1 FROM fulfillment.delivery_sync_outbox e
        WHERE ARRAY[fulfillment.private_delivery_media_uuid(e.payload->'signature_asset_id'),
                    fulfillment.private_delivery_media_uuid(e.payload->'photo_asset_id')] @> ARRAY[p_asset]
      );
$$;
REVOKE ALL ON FUNCTION fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid)
    TO planext4u_media_owner;
COMMENT ON FUNCTION fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid)
    IS 'Read-only closure and unused-signature evidence. NULL means denied or unknown. Destructive callers require separate write and restore fences.';

RESET ROLE;
