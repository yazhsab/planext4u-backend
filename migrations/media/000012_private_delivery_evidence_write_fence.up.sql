SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- An old worker may already have called object storage after acquiring a
-- cleanup lease. Require a clean admission boundary before installing fences.
LOCK TABLE media.assets,media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (
        SELECT 1 FROM media.processing_jobs j JOIN media.assets a ON a.id=j.asset_id
        WHERE j.completed_at IS NULL AND a.purpose='DELIVERY_SIGNATURE'
          AND (a.status='READY' OR a.lifecycle_state='READY' OR a.ready_at IS NOT NULL)
    ) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='retained delivery signature cleanup is unresolved';
    END IF;
END $$;

CREATE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_SIGNATURE' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL) THEN
        IF TG_OP='DELETE' OR NEW IS DISTINCT FROM OLD THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='ready delivery signature is retained';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF (OLD.purpose='DELIVERY_SIGNATURE' OR NEW.purpose='DELIVERY_SIGNATURE') AND
        (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_id,OLD.purpose,OLD.classification,OLD.resource_id,OLD.object_key)
        IS DISTINCT FROM
        (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_id,NEW.purpose,NEW.classification,NEW.resource_id,NEW.object_key) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature scope is immutable';
    END IF;
    IF OLD.purpose='DELIVERY_SIGNATURE' AND OLD.lifecycle_state IN ('REJECTED','EXPIRED','DELETED') AND
        (NEW.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED') OR NEW.status='READY' OR NEW.ready_at IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery signature cannot be made ready';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_delivery_signature_asset() FROM PUBLIC;
CREATE TRIGGER protect_ready_delivery_signature_asset BEFORE UPDATE OR DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_delivery_signature_asset();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_ready_delivery_signature_asset;

CREATE FUNCTION media.protect_ready_delivery_signature_processing()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    -- Ordinary cleanup is still available for terminal, never-ready uploads.
    -- NOWAIT avoids reversing the existing asset-before-job lock order when
    -- an old worker claims a job and the trigger runs after its row lock.
    PERFORM 1 FROM media.assets a WHERE a.id=NEW.asset_id AND a.purpose='DELIVERY_SIGNATURE'
        AND (a.status='READY' OR a.ready_at IS NOT NULL
             OR a.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED')) FOR SHARE NOWAIT;
    IF FOUND THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature cleanup is not permitted';
    END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature cleanup authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_delivery_signature_processing() FROM PUBLIC;
CREATE TRIGGER protect_ready_delivery_signature_processing BEFORE INSERT OR UPDATE ON media.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_delivery_signature_processing();
ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER protect_ready_delivery_signature_processing;

CREATE VIEW media.private_delivery_signature_reference_guard_installed AS
    SELECT count(*)=2 AS installed
    FROM pg_catalog.pg_trigger t
    WHERE t.tgenabled='A' AND (t.tgrelid,t.tgname,t.tgfoid) IN (
        ('media.assets'::regclass,'protect_ready_delivery_signature_asset','media.protect_ready_delivery_signature_asset()'::regprocedure),
        ('media.processing_jobs'::regclass,'protect_ready_delivery_signature_processing','media.protect_ready_delivery_signature_processing()'::regprocedure));
REVOKE ALL ON media.private_delivery_signature_reference_guard_installed FROM PUBLIC;
GRANT SELECT ON media.private_delivery_signature_reference_guard_installed TO planext4u_fulfillment_owner;

CREATE FUNCTION media.private_delivery_evidence_reference_allowed(
    p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_purpose text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF (p_country IN ('IN','NG') AND p_purpose IN ('DELIVERY_SIGNATURE','DELIVERY_PHOTO') AND
        '00000000-0000-0000-0000-000000000000'::uuid <> ALL(ARRAY[p_asset,p_tenant,p_rider,p_task])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-task:'||p_task::text,0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||p_asset::text,0)) THEN
        RETURN false;
    END IF;
    PERFORM 1 FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=p_task::text AND a.purpose=p_purpose
        AND a.classification='CONFIDENTIAL' AND a.lifecycle_state='READY' AND a.status='READY' AND a.ready_at IS NOT NULL
        FOR SHARE NOWAIT;
    RETURN FOUND;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.private_delivery_evidence_reference_allowed(uuid,uuid,text,uuid,uuid,text) FROM PUBLIC;

CREATE FUNCTION media.private_delivery_signature_reference_allowed(p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.private_delivery_evidence_reference_allowed(p_asset,p_tenant,p_country,p_rider,p_task,'DELIVERY_SIGNATURE');
$$;
CREATE FUNCTION media.private_delivery_photo_reference_allowed(p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.private_delivery_evidence_reference_allowed(p_asset,p_tenant,p_country,p_rider,p_task,'DELIVERY_PHOTO');
$$;
REVOKE ALL ON FUNCTION media.private_delivery_signature_reference_allowed(uuid,uuid,text,uuid,uuid),
    media.private_delivery_photo_reference_allowed(uuid,uuid,text,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.private_delivery_signature_reference_allowed(uuid,uuid,text,uuid,uuid),
    media.private_delivery_photo_reference_allowed(uuid,uuid,text,uuid,uuid) TO planext4u_fulfillment_owner;

-- Keep the source fence available for a later owner executor to recheck a
-- reserved asset. This projection does not admit or mutate Media rows.
CREATE FUNCTION media.lock_delivery_signature_reference_proof(
    p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid
) RETURNS timestamptz LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    closed_at timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country IN ('IN','NG') AND '00000000-0000-0000-0000-000000000000'::uuid <>
         ALL(ARRAY[p_asset,p_tenant,p_rider,p_task])) IS NOT TRUE THEN RETURN NULL; END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
        OR COALESCE(has_table_privilege(current_user,to_regclass('fulfillment.private_delivery_signature_write_fence_installed'),'SELECT'),false) IS NOT TRUE
        OR COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid)'),'EXECUTE'),false) IS NOT TRUE THEN
        RETURN NULL;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature-task:'||p_task::text,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-delivery-signature:'||p_asset::text,0)) THEN
        RETURN NULL;
    END IF;
    closed_at:=fulfillment.private_delivery_signature_unused_after(p_tenant,p_country,p_rider,p_task,p_asset);
    IF closed_at IS NULL OR NOT isfinite(closed_at) OR closed_at>statement_timestamp() THEN RETURN NULL; END IF;
    RETURN closed_at;
EXCEPTION WHEN invalid_schema_name OR undefined_table OR undefined_function OR insufficient_privilege
    OR lock_not_available OR serialization_failure THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.lock_delivery_signature_reference_proof(uuid,uuid,text,uuid,uuid) FROM PUBLIC;

-- This dormant owner function acquires transaction-lifetime locks. A future
-- executor must independently authorize the exact cohort, and keep these
-- locks through its state transition. The timestamp alone authorizes nothing.
CREATE FUNCTION media.lock_unused_ready_delivery_signature(
    p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid
) RETURNS timestamptz LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    asset media.assets%ROWTYPE;
    closed_at timestamptz;
BEGIN
    closed_at:=media.lock_delivery_signature_reference_proof(p_asset,p_tenant,p_country,p_rider,p_task);
    IF closed_at IS NULL THEN RETURN NULL; END IF;
    SELECT a.* INTO asset FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=p_task::text AND a.purpose='DELIVERY_SIGNATURE'
        AND a.classification='CONFIDENTIAL' AND a.lifecycle_state='READY' AND a.status='READY' AND a.version=3
        AND a.content_type='image/png' AND a.size_bytes<=1048576
        AND a.object_key='tenants/'||p_tenant::text||'/owners/'||p_rider::text||'/media/'||p_asset::text
        AND a.rejected_code IS NULL AND a.processed_at IS NULL AND a.visual_processing_version IS NULL
        AND a.private_processing_version IS NULL AND a.processing_source_sha256 IS NULL
        AND isfinite(a.ready_at) AND isfinite(a.created_at) AND isfinite(a.updated_at) AND isfinite(a.upload_expires_at)
        AND a.ready_at>=a.created_at AND a.updated_at>=a.ready_at AND a.upload_expires_at>a.created_at
        AND greatest(a.updated_at,a.upload_expires_at)<=statement_timestamp()
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN NULL; END IF;
    PERFORM 1 FROM media.upload_sessions u WHERE u.asset_id=p_asset ORDER BY u.id FOR UPDATE NOWAIT;
    IF NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=p_asset AND u.asset_id=p_asset
        AND u.expires_at=asset.upload_expires_at AND u.completed_at=asset.ready_at AND u.created_at=asset.created_at)
        OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=p_asset AND u.id<>p_asset)
        OR EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=p_asset) THEN RETURN NULL; END IF;
    RETURN greatest(asset.updated_at,asset.upload_expires_at,closed_at);
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.lock_unused_ready_delivery_signature(uuid,uuid,text,uuid,uuid) FROM PUBLIC;
COMMENT ON FUNCTION media.lock_unused_ready_delivery_signature(uuid,uuid,text,uuid,uuid)
    IS 'Read-only owner proof with exclusive task, asset and upload fences held through the current transaction. NULL means blocked or unknown.';

RESET ROLE;
