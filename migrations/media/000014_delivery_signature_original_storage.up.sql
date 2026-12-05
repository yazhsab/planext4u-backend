SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- The provisioning authority registers an immutable generation. The digest
-- binds its canonical AWS account, region, bucket and namespace descriptor.
-- The application cannot register namespaces or read their table directly.
CREATE TABLE media.delivery_signature_storage_namespaces (
    id uuid PRIMARY KEY CHECK (id<>'00000000-0000-0000-0000-000000000000'::uuid),
    tenant_id uuid NOT NULL CHECK (tenant_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    country text NOT NULL CHECK (country IN ('IN','NG')),
    descriptor_sha256 text NOT NULL CHECK (descriptor_sha256 ~ '^[a-f0-9]{64}$'),
    UNIQUE (tenant_id,country,descriptor_sha256)
);

-- One binding per initial grant. The asset UUID is also the owner-created
-- upload-session UUID. Provider evidence is written once on READY transition.
CREATE TABLE media.delivery_signature_original_uploads (
    asset_id uuid PRIMARY KEY REFERENCES media.assets(id) REFERENCES media.upload_sessions(id),
    namespace_id uuid NOT NULL REFERENCES media.delivery_signature_storage_namespaces(id),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    rider_id uuid NOT NULL,
    task_id uuid NOT NULL,
    original_key text NOT NULL CHECK (original_key='tenants/'||tenant_id::text||'/owners/'||rider_id::text||'/media/'||asset_id::text),
    grant_created_at timestamptz NOT NULL,
    grant_expires_at timestamptz NOT NULL,
    grant_checksum_sha256 text NOT NULL CHECK (grant_checksum_sha256 ~ '^[a-f0-9]{64}$'),
    provider_version_id text CHECK (octet_length(provider_version_id) BETWEEN 1 AND 1024
        AND provider_version_id<>'null' AND provider_version_id COLLATE "C" ~ '^[!-~]+$'),
    provider_checksum_sha256 text,
    sealed_at timestamptz,
    terminal_state text CHECK (terminal_state IN ('REJECTED','EXPIRED')),
    terminal_reason text CHECK (terminal_reason ~ '^[A-Z][A-Z0-9_]{2,63}$'),
    closed_at timestamptz,
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[asset_id,tenant_id,rider_id,task_id])),
    CHECK (isfinite(grant_created_at) AND isfinite(grant_expires_at)
        AND grant_expires_at-grant_created_at BETWEEN interval '1 minute' AND interval '30 minutes'),
    CHECK (CASE WHEN provider_version_id IS NULL THEN provider_checksum_sha256 IS NULL AND sealed_at IS NULL
        ELSE provider_checksum_sha256 IS NOT NULL AND provider_checksum_sha256=grant_checksum_sha256
            AND sealed_at IS NOT NULL AND isfinite(sealed_at) AND sealed_at>=grant_created_at END),
    CHECK (CASE WHEN terminal_state IS NULL THEN terminal_reason IS NULL AND closed_at IS NULL
        ELSE sealed_at IS NULL AND closed_at IS NOT NULL AND isfinite(closed_at) AND closed_at>=grant_created_at
            AND ((terminal_state='REJECTED' AND terminal_reason IS NOT NULL)
                OR (terminal_state='EXPIRED' AND terminal_reason IS NULL AND closed_at>=grant_expires_at)) END)
);
REVOKE ALL ON media.delivery_signature_storage_namespaces,media.delivery_signature_original_uploads FROM PUBLIC;

CREATE FUNCTION media.protect_delivery_signature_storage_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND TG_TABLE_NAME='delivery_signature_original_uploads' THEN
        IF OLD.sealed_at IS NULL AND OLD.closed_at IS NULL AND (NEW.sealed_at IS NOT NULL OR NEW.closed_at IS NOT NULL) AND
            (to_jsonb(OLD)-ARRAY['provider_version_id','provider_checksum_sha256','sealed_at','terminal_state','terminal_reason','closed_at'])=
            (to_jsonb(NEW)-ARRAY['provider_version_id','provider_checksum_sha256','sealed_at','terminal_state','terminal_reason','closed_at']) THEN RETURN NEW; END IF;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage provenance is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_delivery_signature_storage_history() FROM PUBLIC;
CREATE TRIGGER delivery_signature_namespace_immutable BEFORE UPDATE OR DELETE ON media.delivery_signature_storage_namespaces
    FOR EACH ROW EXECUTE FUNCTION media.protect_delivery_signature_storage_history();
CREATE TRIGGER delivery_signature_namespace_no_truncate BEFORE TRUNCATE ON media.delivery_signature_storage_namespaces
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_delivery_signature_storage_history();
CREATE TRIGGER delivery_signature_origin_immutable BEFORE UPDATE OR DELETE ON media.delivery_signature_original_uploads
    FOR EACH ROW EXECUTE FUNCTION media.protect_delivery_signature_storage_history();
CREATE TRIGGER delivery_signature_origin_no_truncate BEFORE TRUNCATE ON media.delivery_signature_original_uploads
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_delivery_signature_storage_history();
ALTER TABLE media.delivery_signature_storage_namespaces ENABLE ALWAYS TRIGGER delivery_signature_namespace_immutable;
ALTER TABLE media.delivery_signature_storage_namespaces ENABLE ALWAYS TRIGGER delivery_signature_namespace_no_truncate;
ALTER TABLE media.delivery_signature_original_uploads ENABLE ALWAYS TRIGGER delivery_signature_origin_immutable;
ALTER TABLE media.delivery_signature_original_uploads ENABLE ALWAYS TRIGGER delivery_signature_origin_no_truncate;

CREATE FUNCTION media.protect_bound_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF OLD.purpose='DELIVERY_SIGNATURE' THEN
        SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b WHERE b.asset_id=OLD.id;
        IF FOUND THEN
            IF TG_OP='UPDATE' THEN
                IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
                IF OLD.status='PENDING' AND
                    (to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','ready_at','updated_at','rejected_code'])=
                    (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','ready_at','updated_at','rejected_code']) AND
                    ((OLD.lifecycle_state='PENDING_UPLOAD' AND OLD.version=1 AND NEW.status='PENDING'
                        AND NEW.lifecycle_state='PENDING_SCAN' AND NEW.version=2 AND NEW.ready_at IS NULL
                        AND NEW.rejected_code IS NULL AND clock_timestamp()<origin.grant_expires_at)
                    OR (OLD.lifecycle_state='PENDING_SCAN' AND OLD.version=2 AND NEW.status='READY'
                        AND NEW.lifecycle_state='READY' AND NEW.version=3 AND NEW.ready_at=origin.sealed_at
                        AND NEW.rejected_code IS NULL AND NEW.updated_at=origin.sealed_at)
                    OR ((OLD.lifecycle_state,OLD.version) IN (('PENDING_UPLOAD',1),('PENDING_SCAN',2))
                        AND NEW.lifecycle_state=origin.terminal_state AND NEW.version=OLD.version+1 AND NEW.ready_at IS NULL
                        AND NEW.status=CASE origin.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
                        AND NEW.rejected_code IS NOT DISTINCT FROM origin.terminal_reason
                        AND NEW.updated_at=origin.closed_at)) THEN RETURN NEW; END IF;
            END IF;
            -- The existing single-bucket cleanup/rejection route cannot act
            -- on bound originals. A future namespace-aware owner must do so.
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage requires its bound namespace';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_delivery_signature_asset() FROM PUBLIC;
CREATE TRIGGER protect_bound_delivery_signature_asset BEFORE UPDATE OR DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_signature_asset();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_bound_delivery_signature_asset;

CREATE FUNCTION media.protect_bound_delivery_signature_child()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid;
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b WHERE b.asset_id=target;
    IF FOUND THEN
        IF TG_TABLE_NAME='upload_sessions' AND TG_OP='UPDATE' THEN
            IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
            IF OLD.id=origin.asset_id AND OLD.completed_at IS NULL AND NEW.completed_at=COALESCE(origin.sealed_at,origin.closed_at) AND
                (to_jsonb(OLD)-'completed_at')=(to_jsonb(NEW)-'completed_at') THEN RETURN NEW; END IF;
        END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage grant is protected';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_delivery_signature_child() FROM PUBLIC;
CREATE TRIGGER protect_bound_delivery_signature_upload BEFORE INSERT OR UPDATE OR DELETE ON media.upload_sessions
    FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_signature_child();
CREATE TRIGGER protect_bound_delivery_signature_cleanup BEFORE INSERT OR UPDATE ON media.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_signature_child();
ALTER TABLE media.upload_sessions ENABLE ALWAYS TRIGGER protect_bound_delivery_signature_upload;
ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER protect_bound_delivery_signature_cleanup;

CREATE FUNCTION media.fence_delivery_signature_namespace_scope()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE scope_key bigint;
BEGIN
    -- Do not allow a writer with a stale snapshot to miss provisioning.
    IF current_setting('transaction_isolation')<>'read committed' THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage scope must be current';
    END IF;
    scope_key:=hashtextextended('media-delivery-signature-scope:'||NEW.tenant_id::text||':'||NEW.country::text,0);
    IF TG_TABLE_NAME='delivery_signature_storage_namespaces' THEN
        IF pg_try_advisory_xact_lock(scope_key) THEN RETURN NEW; END IF;
    ELSIF pg_try_advisory_xact_lock_shared(scope_key) THEN RETURN NEW;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage scope is busy';
END $$;
REVOKE ALL ON FUNCTION media.fence_delivery_signature_namespace_scope() FROM PUBLIC;
CREATE TRIGGER delivery_signature_namespace_scope_fence BEFORE INSERT ON media.delivery_signature_storage_namespaces
    FOR EACH ROW EXECUTE FUNCTION media.fence_delivery_signature_namespace_scope();
CREATE TRIGGER delivery_signature_grant_scope_fence BEFORE INSERT ON media.assets
    FOR EACH ROW WHEN (NEW.purpose='DELIVERY_SIGNATURE' AND NEW.country IN ('IN','NG'))
    EXECUTE FUNCTION media.fence_delivery_signature_namespace_scope();
ALTER TABLE media.delivery_signature_storage_namespaces ENABLE ALWAYS TRIGGER delivery_signature_namespace_scope_fence;
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER delivery_signature_grant_scope_fence;

CREATE FUNCTION media.require_bound_delivery_signature_grant()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM media.delivery_signature_storage_namespaces n WHERE n.tenant_id=NEW.tenant_id AND n.country=NEW.country)
        AND NOT EXISTS (
            SELECT 1 FROM media.delivery_signature_original_uploads b JOIN media.delivery_signature_storage_namespaces n ON n.id=b.namespace_id
            JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
            WHERE b.asset_id=NEW.id AND b.tenant_id=NEW.tenant_id AND b.country=NEW.country
              AND b.rider_id::text=NEW.owner_id AND b.task_id::text=NEW.resource_id AND b.original_key=NEW.object_key
              AND n.tenant_id=b.tenant_id AND n.country=b.country
              AND b.grant_created_at=NEW.created_at AND b.grant_expires_at=NEW.upload_expires_at
              AND b.grant_checksum_sha256=NEW.checksum_sha256 AND u.created_at=b.grant_created_at AND u.expires_at=b.grant_expires_at
        ) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature requires a provisioned original storage binding';
    END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.require_bound_delivery_signature_grant() FROM PUBLIC;
CREATE CONSTRAINT TRIGGER delivery_signature_origin_required AFTER INSERT ON media.assets
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.purpose='DELIVERY_SIGNATURE' AND NEW.country IN ('IN','NG'))
    EXECUTE FUNCTION media.require_bound_delivery_signature_grant();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER delivery_signature_origin_required;

CREATE FUNCTION media.delivery_signature_original_scope_required(p_tenant uuid,p_country text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM media.delivery_signature_storage_namespaces n
        WHERE n.tenant_id=p_tenant AND n.country=p_country);
$$;
REVOKE ALL ON FUNCTION media.delivery_signature_original_scope_required(uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.delivery_signature_original_scope_required(uuid,text) TO planext4u_media_runtime;

CREATE FUNCTION media.delivery_signature_original_namespace_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM media.delivery_signature_storage_namespaces n WHERE n.id=p_namespace AND n.tenant_id=p_tenant
        AND n.country=p_country AND n.descriptor_sha256=p_descriptor_sha256)
        AND (SELECT count(*)=10 FROM pg_catalog.pg_trigger t WHERE t.tgenabled='A' AND (t.tgrelid,t.tgname,t.tgfoid) IN (
            ('media.delivery_signature_storage_namespaces'::regclass,'delivery_signature_namespace_immutable','media.protect_delivery_signature_storage_history()'::regprocedure),
            ('media.delivery_signature_storage_namespaces'::regclass,'delivery_signature_namespace_no_truncate','media.protect_delivery_signature_storage_history()'::regprocedure),
            ('media.delivery_signature_original_uploads'::regclass,'delivery_signature_origin_immutable','media.protect_delivery_signature_storage_history()'::regprocedure),
            ('media.delivery_signature_original_uploads'::regclass,'delivery_signature_origin_no_truncate','media.protect_delivery_signature_storage_history()'::regprocedure),
            ('media.assets'::regclass,'protect_bound_delivery_signature_asset','media.protect_bound_delivery_signature_asset()'::regprocedure),
            ('media.upload_sessions'::regclass,'protect_bound_delivery_signature_upload','media.protect_bound_delivery_signature_child()'::regprocedure),
            ('media.processing_jobs'::regclass,'protect_bound_delivery_signature_cleanup','media.protect_bound_delivery_signature_child()'::regprocedure),
            ('media.delivery_signature_storage_namespaces'::regclass,'delivery_signature_namespace_scope_fence','media.fence_delivery_signature_namespace_scope()'::regprocedure),
            ('media.assets'::regclass,'delivery_signature_grant_scope_fence','media.fence_delivery_signature_namespace_scope()'::regprocedure),
            ('media.assets'::regclass,'delivery_signature_origin_required','media.require_bound_delivery_signature_grant()'::regprocedure)));
$$;
REVOKE ALL ON FUNCTION media.delivery_signature_original_namespace_ready(uuid,text,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.delivery_signature_original_namespace_ready(uuid,text,uuid,text) TO planext4u_media_runtime;

CREATE FUNCTION media.create_delivery_signature_original_upload(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,
    p_descriptor_sha256 text,p_content_type text,p_checksum_sha256 text,p_size_bytes bigint,
    p_created_at timestamptz,p_expires_at timestamptz
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE canonical_key text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country IN ('IN','NG') AND '00000000-0000-0000-0000-000000000000'::uuid<>
          ALL(ARRAY[p_tenant,p_rider,p_task,p_asset,p_namespace]) AND p_descriptor_sha256 ~ '^[a-f0-9]{64}$'
          AND p_checksum_sha256 ~ '^[a-f0-9]{64}$' AND p_content_type='image/png' AND p_size_bytes BETWEEN 1 AND 1048576
          AND isfinite(p_created_at) AND isfinite(p_expires_at) AND p_expires_at>clock_timestamp()
          AND p_created_at<=clock_timestamp()+interval '30 seconds'
          AND p_expires_at-p_created_at BETWEEN interval '1 minute' AND interval '30 minutes') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-signature-origin:'||p_asset::text,0))
        OR NOT media.delivery_signature_original_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256) THEN RETURN false; END IF;
    canonical_key:='tenants/'||p_tenant::text||'/owners/'||p_rider::text||'/media/'||p_asset::text;
    IF EXISTS (SELECT 1 FROM media.assets a WHERE a.id=p_asset) THEN
        -- Preserve the original namespace and grant on an exact initial retry.
        RETURN EXISTS (SELECT 1 FROM media.delivery_signature_original_uploads b JOIN media.assets a ON a.id=b.asset_id
            JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
            WHERE b.asset_id=p_asset AND b.namespace_id=p_namespace AND b.tenant_id=p_tenant AND b.country=p_country
                AND b.rider_id=p_rider AND b.task_id=p_task AND b.original_key=canonical_key
                AND b.grant_created_at=p_created_at AND b.grant_expires_at=p_expires_at AND b.grant_checksum_sha256=p_checksum_sha256
                AND a.status='PENDING' AND a.lifecycle_state='PENDING_UPLOAD' AND a.version=1 AND a.ready_at IS NULL
                AND a.tenant_id=p_tenant AND a.country=p_country AND a.owner_id=p_rider::text AND a.resource_id=p_task::text
                AND a.purpose='DELIVERY_SIGNATURE' AND a.classification='CONFIDENTIAL' AND a.object_key=canonical_key
                AND a.content_type=p_content_type AND a.size_bytes=p_size_bytes AND a.checksum_sha256=p_checksum_sha256
                AND a.created_at=p_created_at AND a.upload_expires_at=p_expires_at
                AND u.created_at=p_created_at AND u.expires_at=p_expires_at AND u.completed_at IS NULL);
    END IF;
    INSERT INTO media.assets(id,tenant_id,country,owner_id,resource_id,object_key,content_type,size_bytes,checksum_sha256,
        status,classification,purpose,lifecycle_state,created_at,updated_at,upload_expires_at,version)
    VALUES(p_asset,p_tenant,p_country,p_rider::text,p_task::text,canonical_key,p_content_type,p_size_bytes,p_checksum_sha256,
        'PENDING','CONFIDENTIAL','DELIVERY_SIGNATURE','PENDING_UPLOAD',p_created_at,p_created_at,p_expires_at,1);
    INSERT INTO media.upload_sessions(id,asset_id,expires_at,created_at) VALUES(p_asset,p_asset,p_expires_at,p_created_at);
    INSERT INTO media.delivery_signature_original_uploads(asset_id,namespace_id,tenant_id,country,rider_id,task_id,original_key,
        grant_created_at,grant_expires_at,grant_checksum_sha256)
    VALUES(p_asset,p_namespace,p_tenant,p_country,p_rider,p_task,canonical_key,p_created_at,p_expires_at,p_checksum_sha256);
    RETURN true;
EXCEPTION WHEN unique_violation OR lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.create_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.create_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz) TO planext4u_media_runtime;

-- Locks the asset before its upload row, matching existing Media writers.
-- Namespace and original binding are immutable for the grant lifetime.
CREATE FUNCTION media.lock_delivery_signature_original_upload(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor_sha256 text
) RETURNS TABLE(asset media.assets,origin media.delivery_signature_original_uploads,upload media.upload_sessions)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT media.delivery_signature_original_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256) THEN RETURN; END IF;
    SELECT a.* INTO asset FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=p_task::text AND a.purpose='DELIVERY_SIGNATURE' AND a.classification='CONFIDENTIAL'
        AND a.content_type='image/png' AND a.size_bytes BETWEEN 1 AND 1048576 AND a.processed_at IS NULL
        AND a.visual_processing_version IS NULL AND a.private_processing_version IS NULL AND a.processing_source_sha256 IS NULL FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b
        WHERE b.asset_id=p_asset AND b.namespace_id=p_namespace AND b.tenant_id=p_tenant AND b.country=p_country
            AND b.rider_id=p_rider AND b.task_id=p_task AND b.original_key=asset.object_key
            AND b.grant_created_at=asset.created_at AND b.grant_expires_at=asset.upload_expires_at
            AND b.grant_checksum_sha256=asset.checksum_sha256;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT u.* INTO upload FROM media.upload_sessions u WHERE u.id=p_asset AND u.asset_id=p_asset
        AND u.created_at=origin.grant_created_at AND u.expires_at=origin.grant_expires_at FOR UPDATE NOWAIT;
    IF NOT FOUND OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=p_asset AND u.id<>p_asset)
        OR EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=p_asset) THEN RETURN; END IF;
    RETURN NEXT;
END $$;
REVOKE ALL ON FUNCTION media.lock_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text) FROM PUBLIC;

CREATE FUNCTION media.seal_delivery_signature_original_upload(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,
    p_descriptor_sha256 text,p_provider_version_id text,p_provider_checksum_sha256 text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
DECLARE asset media.assets%ROWTYPE;
DECLARE upload media.upload_sessions%ROWTYPE;
DECLARE locked record;
DECLARE observed timestamptz;
BEGIN
    IF (p_provider_checksum_sha256 ~ '^[a-f0-9]{64}$' AND octet_length(p_provider_version_id) BETWEEN 1 AND 1024
        AND p_provider_version_id<>'null' AND p_provider_version_id COLLATE "C" ~ '^[!-~]+$') IS NOT TRUE THEN RETURN false; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload(p_tenant,p_country,p_rider,p_task,p_asset,p_namespace,p_descriptor_sha256);
    IF NOT FOUND THEN RETURN false; END IF;
    asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
    IF origin.grant_checksum_sha256<>p_provider_checksum_sha256 OR origin.closed_at IS NOT NULL OR asset.rejected_code IS NOT NULL THEN RETURN false; END IF;
    IF origin.sealed_at IS NOT NULL THEN
        RETURN origin.provider_version_id=p_provider_version_id AND origin.provider_checksum_sha256=p_provider_checksum_sha256
            AND asset.status='READY' AND asset.lifecycle_state='READY' AND asset.version=3
            AND asset.ready_at IS NOT DISTINCT FROM origin.sealed_at AND upload.completed_at IS NOT DISTINCT FROM origin.sealed_at;
    END IF;
    observed:=clock_timestamp();
    IF (asset.status='PENDING' AND asset.lifecycle_state='PENDING_SCAN' AND asset.version=2 AND asset.ready_at IS NULL
        AND upload.completed_at IS NULL AND observed>=origin.grant_created_at) IS NOT TRUE THEN RETURN false; END IF;
    UPDATE media.delivery_signature_original_uploads SET provider_version_id=p_provider_version_id,
        provider_checksum_sha256=p_provider_checksum_sha256,sealed_at=observed WHERE asset_id=p_asset;
    UPDATE media.assets SET status='READY',lifecycle_state='READY',version=3,ready_at=observed,updated_at=observed WHERE id=p_asset;
    UPDATE media.upload_sessions SET completed_at=observed WHERE id=p_asset;
    RETURN true;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.seal_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.seal_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text) TO planext4u_media_runtime;

CREATE FUNCTION media.close_delivery_signature_original_upload(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,
    p_descriptor_sha256 text,p_expected_version bigint,p_outcome text,p_reason text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
DECLARE asset media.assets%ROWTYPE;
DECLARE upload media.upload_sessions%ROWTYPE;
DECLARE locked record;
DECLARE observed timestamptz;
DECLARE terminal_status text;
BEGIN
    IF (p_expected_version IN (1,2) AND ((p_outcome='REJECTED' AND p_reason ~ '^[A-Z][A-Z0-9_]{2,63}$'
        AND (p_expected_version=2 OR p_reason='UPLOAD_METADATA_MISMATCH'))
        OR (p_outcome='EXPIRED' AND p_reason IS NULL))) IS NOT TRUE THEN RETURN false; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload(p_tenant,p_country,p_rider,p_task,p_asset,p_namespace,p_descriptor_sha256);
    IF NOT FOUND THEN RETURN false; END IF;
    asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
    IF origin.sealed_at IS NOT NULL OR asset.ready_at IS NOT NULL THEN RETURN false; END IF;
    terminal_status:=CASE p_outcome WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END;
    IF origin.closed_at IS NOT NULL THEN
        RETURN origin.terminal_state=p_outcome AND origin.terminal_reason IS NOT DISTINCT FROM p_reason
            AND asset.status=terminal_status AND asset.lifecycle_state=p_outcome AND asset.version=p_expected_version+1
            AND asset.rejected_code IS NOT DISTINCT FROM p_reason AND upload.completed_at IS NOT DISTINCT FROM origin.closed_at;
    END IF;
    observed:=clock_timestamp();
    IF (asset.status='PENDING' AND (asset.lifecycle_state,asset.version) IN (('PENDING_UPLOAD',1),('PENDING_SCAN',2))
        AND asset.version=p_expected_version AND asset.rejected_code IS NULL AND upload.completed_at IS NULL
        AND observed>=origin.grant_created_at AND (p_outcome<>'EXPIRED' OR observed>=origin.grant_expires_at)) IS NOT TRUE THEN RETURN false; END IF;
    UPDATE media.delivery_signature_original_uploads SET terminal_state=p_outcome,terminal_reason=p_reason,closed_at=observed WHERE asset_id=p_asset;
    UPDATE media.assets SET status=terminal_status,lifecycle_state=p_outcome,version=p_expected_version+1,
        rejected_code=p_reason,updated_at=observed WHERE id=p_asset;
    UPDATE media.upload_sessions SET completed_at=observed WHERE id=p_asset;
    RETURN true;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.close_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.close_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,text,text) TO planext4u_media_runtime;

CREATE FUNCTION media.read_delivery_signature_original_storage(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid)
RETURNS TABLE(namespace_id uuid,descriptor_sha256 text,original_key text,grant_created_at timestamptz,grant_expires_at timestamptz,
    provider_version_id text,provider_checksum_sha256 text,sealed_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE asset media.assets%ROWTYPE;
BEGIN
    SELECT a.* INTO asset FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=p_task::text AND a.purpose='DELIVERY_SIGNATURE';
    IF NOT FOUND OR NOT EXISTS (SELECT 1 FROM media.delivery_signature_original_uploads b WHERE b.asset_id=p_asset) THEN RETURN; END IF;
    RETURN QUERY SELECT n.id,n.descriptor_sha256,b.original_key,b.grant_created_at,b.grant_expires_at,
        b.provider_version_id,b.provider_checksum_sha256,b.sealed_at
    FROM media.delivery_signature_original_uploads b JOIN media.delivery_signature_storage_namespaces n
        ON n.id=b.namespace_id AND n.tenant_id=b.tenant_id AND n.country=b.country
    JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
    WHERE b.asset_id=p_asset AND b.tenant_id=p_tenant AND b.country=p_country AND b.rider_id=p_rider AND b.task_id=p_task
        AND asset.classification='CONFIDENTIAL' AND b.original_key=asset.object_key AND b.grant_created_at=asset.created_at
        AND b.grant_expires_at=asset.upload_expires_at AND b.grant_checksum_sha256=asset.checksum_sha256
        AND u.created_at=b.grant_created_at AND u.expires_at=b.grant_expires_at
        AND ((b.sealed_at IS NULL AND b.closed_at IS NULL AND asset.status='PENDING' AND asset.ready_at IS NULL AND u.completed_at IS NULL
            AND (asset.lifecycle_state,asset.version) IN (('PENDING_UPLOAD',1),('PENDING_SCAN',2)))
          OR (asset.status='READY' AND asset.lifecycle_state='READY' AND asset.version=3
            AND asset.ready_at=b.sealed_at AND u.completed_at=b.sealed_at)
          OR (asset.status=CASE b.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
            AND asset.lifecycle_state=b.terminal_state AND asset.version IN (2,3) AND asset.ready_at IS NULL
            AND asset.rejected_code IS NOT DISTINCT FROM b.terminal_reason
            AND asset.updated_at=b.closed_at AND u.completed_at=b.closed_at));
    IF NOT FOUND THEN
        -- Callers may use the legacy route only when no binding ever existed.
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage provenance does not match its grant';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION media.read_delivery_signature_original_storage(uuid,text,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.read_delivery_signature_original_storage(uuid,text,uuid,uuid,uuid) TO planext4u_media_runtime;

-- Leave existing legacy admission and its cap intact for unbound rows only.
-- This migration reserves the new cohort until independent restore authority
-- and a namespace-aware provider worker can consume the binding.
CREATE OR REPLACE FUNCTION media.enqueue_unused_delivery_signature_erasure(
    p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    rider uuid;
    days integer;
    observed timestamptz;
    cutoff timestamptz;
    reference_at timestamptz;
    candidate record;
    candidates uuid[];
    eligible uuid[]:=ARRAY[]::uuid[];
    retained_at timestamptz[]:=ARRAY[]::timestamptz[];
    pending text[];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_tenant IS NOT NULL AND p_country IN ('IN','NG') AND p_subject ~
         '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
         AND p_change ~ '^change-[0-9a-f]{64}$' AND p_revision>0 AND p_evidence IS NOT NULL
         AND p_catalog ~ '^[0-9a-f]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    rider:=p_subject::uuid;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF NOT media.unused_delivery_signature_erasure_ready() THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0));
    days:=media.unused_delivery_signature_retention_days(p_tenant,p_country,rider,p_change,p_revision,p_evidence,p_catalog);
    IF days IS NULL THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('media-unused-signature-scope:'||p_tenant::text||':'||p_country||':'||p_subject,0));
    IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a WHERE a.change_id=p_change) THEN
        IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a
            JOIN media.unused_delivery_signature_erasure_requests r ON r.change_id=a.request_id
            WHERE a.change_id=p_change AND a.policy_revision=p_revision AND a.evidence_id=p_evidence
              AND a.catalog_fingerprint=p_catalog AND r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider) THEN
            RETURN 'QUEUED';
        END IF;
        RETURN 'BLOCKED';
    END IF;
    observed:=clock_timestamp();
    cutoff:=observed-days*interval '24 hours';
    SELECT ARRAY(SELECT r.change_id FROM media.unused_delivery_signature_erasure_requests r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider
          AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
              WHERE j.request_id=r.change_id AND j.completed_at IS NULL) LIMIT 2) INTO pending;
    IF cardinality(pending)>1 THEN RETURN 'BLOCKED'; END IF;
    IF cardinality(pending)=1 THEN
        IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a
                   WHERE a.request_id=pending[1] AND a.policy_revision>=p_revision)
            OR EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
                WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND j.last_retained_at>cutoff) THEN
            RETURN 'BLOCKED';
        END IF;
        INSERT INTO media.unused_delivery_signature_erasure_approvals
            VALUES(p_change,pending[1],p_revision,p_evidence,p_catalog);
        UPDATE media.unused_delivery_signature_erasure_jobs j SET last_status='QUEUED',
            next_attempt_at=greatest(observed,j.upload_expires_at)
        WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND (j.lease_until IS NULL OR j.lease_until<=observed);
        RETURN 'QUEUED';
    END IF;
    SELECT ARRAY(SELECT a.id FROM media.assets a WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.owner_id=p_subject
        AND a.purpose='DELIVERY_SIGNATURE' AND a.classification='CONFIDENTIAL' AND a.lifecycle_state='READY' AND a.version=3
        AND NOT EXISTS (SELECT 1 FROM media.delivery_signature_original_uploads b WHERE b.asset_id=a.id)
        ORDER BY a.id LIMIT 33) INTO candidates;
    IF cardinality(candidates) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    FOR candidate IN SELECT a.id,a.resource_id FROM media.assets a WHERE a.id=ANY(candidates) ORDER BY a.id LOOP
        IF candidate.resource_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN CONTINUE; END IF;
        reference_at:=media.lock_unused_ready_delivery_signature(candidate.id,p_tenant,p_country,rider,candidate.resource_id::uuid);
        IF reference_at<=cutoff THEN
            eligible:=array_append(eligible,candidate.id);
            retained_at:=array_append(retained_at,reference_at);
        END IF;
    END LOOP;
    IF cardinality(eligible)=0 THEN RETURN 'BLOCKED'; END IF;
    INSERT INTO media.unused_delivery_signature_erasure_requests VALUES(p_change,p_tenant,p_country,rider,observed,cardinality(eligible));
    INSERT INTO media.unused_delivery_signature_erasure_approvals VALUES(p_change,p_change,p_revision,p_evidence,p_catalog);
    INSERT INTO media.unused_delivery_signature_erasure_jobs(asset_id,request_id,task_id,last_retained_at,upload_expires_at,next_attempt_at)
        SELECT a.id,p_change,a.resource_id::uuid,e.last_retained,a.upload_expires_at,observed
        FROM unnest(eligible,retained_at) AS e(asset_id,last_retained) JOIN media.assets a ON a.id=e.asset_id;
    UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=observed
        WHERE a.id=ANY(eligible);
    RETURN 'QUEUED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;

RESET ROLE;
