SET ROLE planext4u_media_owner;

-- A worker admitted by the old schema may still hold an object-store grant.
LOCK TABLE media.assets, media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (
        SELECT 1 FROM media.processing_jobs j JOIN media.assets a ON a.id=j.asset_id
        WHERE j.completed_at IS NULL AND a.purpose='IDENTITY_DOCUMENT'
          AND (a.status='READY' OR a.lifecycle_state='READY' OR a.ready_at IS NOT NULL)
    ) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='retained identity document cleanup is unresolved';
    END IF;
END $$;

-- The invoker is the Media owner only inside the governed erasure function.
CREATE FUNCTION media.protect_ready_identity_document_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='IDENTITY_DOCUMENT' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL) THEN
        IF TG_OP='UPDATE' THEN
            IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
            IF current_user='planext4u_media_owner'
                AND OLD.status='READY' AND OLD.lifecycle_state='READY' AND OLD.version=3 AND OLD.ready_at IS NOT NULL
                AND NEW.status='DELETED' AND NEW.lifecycle_state='DELETED' AND NEW.version=4
                AND NEW.updated_at>=OLD.updated_at
                AND (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','updated_at'])
                    =(to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','updated_at']) THEN
                IF EXISTS (
                    SELECT 1 FROM media.private_media_erasure_requests r
                    WHERE r.tenant_id=OLD.tenant_id AND r.country=OLD.country AND r.owner_id=OLD.owner_id
                      AND r.queued_at=NEW.updated_at
                ) THEN RETURN NEW; END IF;
            END IF;
        END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='ready identity document is retained';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF OLD.purpose='IDENTITY_DOCUMENT' AND OLD.lifecycle_state IN ('REJECTED','EXPIRED','DELETED') AND
        (NEW.status='READY' OR NEW.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED') OR NEW.ready_at IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal identity document cannot be made ready';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_identity_document_asset() FROM PUBLIC;
CREATE TRIGGER protect_ready_identity_document_asset BEFORE UPDATE OR DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_identity_document_asset();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_ready_identity_document_asset;

CREATE FUNCTION media.protect_ready_identity_document_processing()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    -- Identity scanning is synchronous. Only never-ready terminal uploads
    -- may enter the ordinary cleanup queue.
    PERFORM 1 FROM media.assets a WHERE a.id=NEW.asset_id AND a.purpose='IDENTITY_DOCUMENT'
        AND (a.status='READY' OR a.ready_at IS NOT NULL
             OR a.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED')) FOR SHARE NOWAIT;
    IF FOUND THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='identity document cleanup is not permitted';
    END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='identity document cleanup authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.protect_ready_identity_document_processing() FROM PUBLIC;
CREATE TRIGGER protect_ready_identity_document_processing BEFORE INSERT OR UPDATE ON media.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_ready_identity_document_processing();
ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER protect_ready_identity_document_processing;

RESET ROLE;
