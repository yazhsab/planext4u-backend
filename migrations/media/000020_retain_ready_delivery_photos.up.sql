SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.assets,media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (
        SELECT 1 FROM media.processing_jobs j JOIN media.assets a ON a.id=j.asset_id
        WHERE j.completed_at IS NULL AND a.purpose='DELIVERY_PHOTO'
          AND (a.status='READY' OR a.lifecycle_state='READY' OR a.ready_at IS NOT NULL
            OR a.processed_at IS NOT NULL OR a.private_processing_version IS NOT NULL)
    ) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='retained delivery photo cleanup is unresolved';
    END IF;
END $$;

CREATE FUNCTION media.protect_ready_delivery_photo_asset()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_PHOTO' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL
            OR OLD.processed_at IS NOT NULL OR OLD.private_processing_version IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='ready delivery photo is retained';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF (OLD.purpose='DELIVERY_PHOTO' OR NEW.purpose='DELIVERY_PHOTO') AND
        (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_id,OLD.purpose,OLD.classification,OLD.resource_id)
        IS DISTINCT FROM
        (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_id,NEW.purpose,NEW.classification,NEW.resource_id) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo scope is immutable';
    END IF;
    IF OLD.purpose='DELIVERY_PHOTO' AND OLD.lifecycle_state IN ('REJECTED','EXPIRED','DELETED') AND
        (NEW.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED') OR NEW.status='READY' OR NEW.ready_at IS NOT NULL
            OR NEW.processed_at IS NOT NULL OR NEW.private_processing_version IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery photo cannot be made ready';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_delivery_photo_asset() FROM PUBLIC;
CREATE TRIGGER protect_ready_delivery_photo_asset BEFORE UPDATE OR DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_delivery_photo_asset();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_ready_delivery_photo_asset;

CREATE FUNCTION media.protect_ready_delivery_photo_processing()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    asset_ids uuid[];
    retained media.assets%ROWTYPE;
BEGIN
    IF TG_OP='INSERT' THEN asset_ids:=ARRAY[NEW.asset_id];
    ELSIF TG_OP='DELETE' THEN asset_ids:=ARRAY[OLD.asset_id];
    ELSE asset_ids:=ARRAY[OLD.asset_id,NEW.asset_id]; END IF;

    -- A legacy claimer may already hold the job lock. Lock exact photo
    -- rows NOWAIT before inspecting state, including a pending row that
    -- another transaction could be promoting to READY.
    FOR retained IN SELECT a.* FROM media.assets a WHERE a.id=ANY(asset_ids) AND a.purpose='DELIVERY_PHOTO'
        ORDER BY a.id FOR SHARE NOWAIT LOOP
        IF TG_OP='UPDATE' AND (OLD.asset_id,OLD.tenant_id,OLD.country,OLD.owner_id)
            IS DISTINCT FROM (NEW.asset_id,NEW.tenant_id,NEW.country,NEW.owner_id) THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo processing scope is immutable';
        END IF;
        IF retained.status='READY' OR retained.lifecycle_state='READY' OR retained.ready_at IS NOT NULL
            OR retained.processed_at IS NOT NULL OR retained.private_processing_version IS NOT NULL THEN
            -- The normal processor seals the derivative and acknowledges
            -- its existing lease in the same transaction.
            IF TG_OP='UPDATE' AND retained.lifecycle_state='READY' AND retained.status='READY'
                AND (OLD.asset_id,OLD.tenant_id,OLD.country,OLD.owner_id)=(retained.id,retained.tenant_id,retained.country,retained.owner_id)
                AND OLD.completed_at IS NULL AND OLD.lease_token IS NOT NULL AND OLD.lease_until IS NOT NULL
                AND NEW.completed_at IS NOT NULL AND isfinite(NEW.completed_at)
                AND NEW.completed_at BETWEEN OLD.created_at AND OLD.lease_until
                AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL
                AND (to_jsonb(NEW)-ARRAY['completed_at','lease_token','lease_until'])
                    =(to_jsonb(OLD)-ARRAY['completed_at','lease_token','lease_until']) THEN
                RETURN NEW;
            END IF;
            RAISE SQLSTATE 'P4M01' USING MESSAGE='ready delivery photo cleanup is not permitted';
        END IF;
    END LOOP;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo cleanup authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_delivery_photo_processing() FROM PUBLIC;
CREATE TRIGGER protect_ready_delivery_photo_processing BEFORE INSERT OR UPDATE OR DELETE ON media.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_delivery_photo_processing();
ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER protect_ready_delivery_photo_processing;

RESET ROLE;
