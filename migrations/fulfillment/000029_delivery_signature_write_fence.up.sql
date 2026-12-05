SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE TYPE fulfillment.private_delivery_write_scope AS (
    tenant_id uuid,
    country text,
    rider_id uuid,
    principal_id uuid,
    task_id uuid,
    related_task_id uuid,
    signature jsonb,
    photo jsonb,
    valid_binding boolean
);

CREATE FUNCTION fulfillment.private_delivery_replay_write_scope(
    p_tenant uuid,p_country text,p_subject uuid,p_operation text,p_payload jsonb
) RETURNS fulfillment.private_delivery_write_scope LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT ROW(p_tenant,p_country,rider,p_subject,
        payload_task,operation_task,p_payload->'pod_signature_asset_id',p_payload->'pod_blurred_asset_id',
        payload_task=operation_task AND rider=p_subject)::fulfillment.private_delivery_write_scope
    FROM (
        SELECT fulfillment.private_delivery_media_uuid(p_payload->'id') AS payload_task,
               fulfillment.private_delivery_media_uuid(p_payload->'assigned_rider_id') AS rider,
               fulfillment.private_delivery_media_uuid(substring(p_operation
                   from '^(?:accept|offer|reassign|task:PICKED_UP|task:DELIVERED):(.+)$')) AS operation_task
    ) AS scope;
$$;

CREATE FUNCTION fulfillment.private_delivery_outbox_write_scope(
    p_tenant uuid,p_country text,p_task uuid,p_payload jsonb
) RETURNS fulfillment.private_delivery_write_scope LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT ROW(p_tenant,p_country,fulfillment.private_delivery_media_uuid(p_payload->'rider_id'),NULL,
        p_task,fulfillment.private_delivery_media_uuid(p_payload->'task_id'),
        p_payload->'signature_asset_id',p_payload->'photo_asset_id',
        fulfillment.private_delivery_media_uuid(p_payload->'task_id')=p_task
            AND fulfillment.private_delivery_media_uuid(p_payload->'tenant_id')=p_tenant
            AND p_payload->>'country'=p_country)::fulfillment.private_delivery_write_scope;
$$;

-- The owner proof covers the task, its acknowledgment history and globally
-- unique evidence locators. Lock old and new task associations first, then
-- old and new asset IDs, sorting UUIDs within each group. A writer may
-- already hold a row lock, so it must never wait on these advisory locks.
CREATE FUNCTION fulfillment.lock_private_delivery_write_keys(p_tasks uuid[],p_assets uuid[])
RETURNS void LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE target uuid;
BEGIN
    FOR target IN SELECT DISTINCT id FROM unnest(p_tasks) AS item(id) WHERE id IS NOT NULL ORDER BY id LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-task:'||target::text,0)) THEN
            RAISE serialization_failure USING MESSAGE='delivery evidence task is busy';
        END IF;
    END LOOP;
    FOR target IN SELECT DISTINCT id FROM unnest(p_assets) AS item(id) WHERE id IS NOT NULL ORDER BY id LOOP
        IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||target::text,0)) THEN
            RAISE serialization_failure USING MESSAGE='delivery evidence reference is busy';
        END IF;
    END LOOP;
END $$;

CREATE FUNCTION fulfillment.require_private_delivery_reference(
    p_scope fulfillment.private_delivery_write_scope,p_asset uuid,p_signature boolean
) RETURNS void LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE allowed boolean;
BEGIN
    IF p_asset IS NULL OR p_scope.valid_binding IS DISTINCT FROM true
        OR p_scope.task_id IS NULL OR p_scope.rider_id IS NULL THEN
        RAISE check_violation USING MESSAGE='delivery evidence reference scope is invalid';
    END IF;
    -- The matching Media migration is later in a fresh ordered install. The
    -- writer still locks the exact keys before this check. No executor can
    -- use the proof before both owners have installed their markers.
    -- Catalog lookup observes a newly installed marker even when this
    -- writer holds a SERIALIZABLE snapshot from before the installation.
    IF to_regclass('media.private_delivery_signature_reference_guard_installed') IS NULL THEN RETURN; END IF;
    IF NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE) THEN
        RAISE check_violation USING MESSAGE='delivery evidence reference authority is unavailable';
    END IF;
    IF p_signature THEN
        allowed:=media.private_delivery_signature_reference_allowed(
            p_asset,p_scope.tenant_id,p_scope.country,p_scope.rider_id,p_scope.task_id);
    ELSE
        allowed:=media.private_delivery_photo_reference_allowed(
            p_asset,p_scope.tenant_id,p_scope.country,p_scope.rider_id,p_scope.task_id);
    END IF;
    IF allowed IS DISTINCT FROM true THEN
        RAISE check_violation USING MESSAGE='delivery evidence reference is unavailable';
    END IF;
EXCEPTION WHEN undefined_function OR undefined_table OR invalid_schema_name OR insufficient_privilege THEN
    RAISE check_violation USING MESSAGE='delivery evidence reference authority is unavailable';
END $$;

CREATE FUNCTION fulfillment.protect_private_delivery_references()
RETURNS trigger LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    before_row fulfillment.private_delivery_write_scope;
    after_row fulfillment.private_delivery_write_scope;
    after_signature uuid;
    after_photo uuid;
    binding_changed boolean;
BEGIN
    IF TG_OP='TRUNCATE' THEN
        RAISE check_violation USING MESSAGE='retained delivery evidence cannot be truncated';
    END IF;
    IF TG_TABLE_NAME='delivery_tasks' THEN
        IF TG_OP<>'INSERT' THEN
            before_row:=ROW(OLD.tenant_id,OLD.country::text,OLD.assigned_rider_identity_id,NULL,OLD.id,NULL,
                to_jsonb(OLD.pod_signature_asset_id),to_jsonb(OLD.pod_blurred_asset_id),true);
        END IF;
        IF TG_OP<>'DELETE' THEN
            after_row:=ROW(NEW.tenant_id,NEW.country::text,NEW.assigned_rider_identity_id,NULL,NEW.id,NULL,
                to_jsonb(NEW.pod_signature_asset_id),to_jsonb(NEW.pod_blurred_asset_id),true);
        END IF;
    ELSIF TG_TABLE_NAME='idempotency_records' THEN
        IF TG_OP<>'INSERT' THEN
            before_row:=fulfillment.private_delivery_replay_write_scope(OLD.tenant_id,OLD.country,OLD.subject_id,OLD.operation,OLD.response_payload);
        END IF;
        IF TG_OP<>'DELETE' THEN
            after_row:=fulfillment.private_delivery_replay_write_scope(NEW.tenant_id,NEW.country,NEW.subject_id,NEW.operation,NEW.response_payload);
        END IF;
    ELSE
        IF TG_OP<>'INSERT' THEN
            before_row:=fulfillment.private_delivery_outbox_write_scope(OLD.tenant_id,OLD.country,OLD.task_id,OLD.payload);
        END IF;
        IF TG_OP<>'DELETE' THEN
            after_row:=fulfillment.private_delivery_outbox_write_scope(NEW.tenant_id,NEW.country,NEW.task_id,NEW.payload);
        END IF;
    END IF;
    after_signature:=fulfillment.private_delivery_media_uuid(after_row.signature);
    after_photo:=fulfillment.private_delivery_media_uuid(after_row.photo);
    PERFORM fulfillment.lock_private_delivery_write_keys(
        ARRAY[before_row.task_id,before_row.related_task_id,after_row.task_id,after_row.related_task_id],
        ARRAY[fulfillment.private_delivery_media_uuid(before_row.signature),
              fulfillment.private_delivery_media_uuid(before_row.photo),after_signature,after_photo]);
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;

    -- Recheck new bindings, including restored references under an alternate
    -- field. Unchanged historical references can still be acknowledged or
    -- replayed when their original Media row is no longer available.
    binding_changed:=(before_row.tenant_id,before_row.country,before_row.rider_id,before_row.principal_id,
        before_row.task_id,before_row.related_task_id,before_row.valid_binding)
        IS DISTINCT FROM (after_row.tenant_id,after_row.country,after_row.rider_id,after_row.principal_id,
        after_row.task_id,after_row.related_task_id,after_row.valid_binding);
    IF after_row.signature IS NOT NULL
        AND (binding_changed OR before_row.signature IS DISTINCT FROM after_row.signature) THEN
        PERFORM fulfillment.require_private_delivery_reference(after_row,after_signature,true);
    END IF;
    IF after_row.photo IS NOT NULL AND (binding_changed OR before_row.photo IS DISTINCT FROM after_row.photo) THEN
        PERFORM fulfillment.require_private_delivery_reference(after_row,after_photo,false);
    END IF;
    RETURN NEW;
END $$;

REVOKE ALL ON FUNCTION fulfillment.private_delivery_replay_write_scope(uuid,text,uuid,text,jsonb),
    fulfillment.private_delivery_outbox_write_scope(uuid,text,uuid,jsonb),
    fulfillment.lock_private_delivery_write_keys(uuid[],uuid[]),
    fulfillment.require_private_delivery_reference(fulfillment.private_delivery_write_scope,uuid,boolean),
    fulfillment.protect_private_delivery_references() FROM PUBLIC;

CREATE TRIGGER private_delivery_task_write_fence BEFORE INSERT OR UPDATE OR DELETE ON fulfillment.delivery_tasks
    FOR EACH ROW EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
CREATE TRIGGER private_delivery_replay_write_fence BEFORE INSERT OR UPDATE OR DELETE ON fulfillment.idempotency_records
    FOR EACH ROW EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
CREATE TRIGGER private_delivery_outbox_write_fence BEFORE INSERT OR UPDATE OR DELETE ON fulfillment.delivery_sync_outbox
    FOR EACH ROW EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
CREATE TRIGGER private_delivery_task_no_truncate BEFORE TRUNCATE ON fulfillment.delivery_tasks
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
CREATE TRIGGER private_delivery_replay_no_truncate BEFORE TRUNCATE ON fulfillment.idempotency_records
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
CREATE TRIGGER private_delivery_outbox_no_truncate BEFORE TRUNCATE ON fulfillment.delivery_sync_outbox
    FOR EACH STATEMENT EXECUTE FUNCTION fulfillment.protect_private_delivery_references();
ALTER TABLE fulfillment.delivery_tasks ENABLE ALWAYS TRIGGER private_delivery_task_write_fence;
ALTER TABLE fulfillment.delivery_tasks ENABLE ALWAYS TRIGGER private_delivery_task_no_truncate;
ALTER TABLE fulfillment.idempotency_records ENABLE ALWAYS TRIGGER private_delivery_replay_write_fence;
ALTER TABLE fulfillment.idempotency_records ENABLE ALWAYS TRIGGER private_delivery_replay_no_truncate;
ALTER TABLE fulfillment.delivery_sync_outbox ENABLE ALWAYS TRIGGER private_delivery_outbox_write_fence;
ALTER TABLE fulfillment.delivery_sync_outbox ENABLE ALWAYS TRIGGER private_delivery_outbox_no_truncate;

CREATE VIEW fulfillment.private_delivery_signature_write_fence_installed AS
    SELECT count(*)=6 AS installed
    FROM pg_trigger
    WHERE tgfoid='fulfillment.protect_private_delivery_references()'::regprocedure AND tgenabled='A'
        AND (tgrelid,tgname) IN (
            ('fulfillment.delivery_tasks'::regclass,'private_delivery_task_write_fence'),
            ('fulfillment.delivery_tasks'::regclass,'private_delivery_task_no_truncate'),
            ('fulfillment.idempotency_records'::regclass,'private_delivery_replay_write_fence'),
            ('fulfillment.idempotency_records'::regclass,'private_delivery_replay_no_truncate'),
            ('fulfillment.delivery_sync_outbox'::regclass,'private_delivery_outbox_write_fence'),
            ('fulfillment.delivery_sync_outbox'::regclass,'private_delivery_outbox_no_truncate'));
REVOKE ALL ON fulfillment.private_delivery_signature_write_fence_installed FROM PUBLIC;
GRANT SELECT ON fulfillment.private_delivery_signature_write_fence_installed TO planext4u_media_owner;

RESET ROLE;
