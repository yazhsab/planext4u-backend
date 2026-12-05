SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
LOCK TABLE media.assets,media.upload_sessions,media.processing_jobs IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE media.delivery_photo_storage_namespaces (
    id uuid PRIMARY KEY CHECK(id<>'00000000-0000-0000-0000-000000000000'::uuid),
    tenant_id uuid NOT NULL CHECK(tenant_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    country text NOT NULL CHECK(country='IN'),
    descriptor_sha256 text NOT NULL CHECK(descriptor_sha256 ~ '^[a-f0-9]{64}$' AND descriptor_sha256<>repeat('0',64)),
    provisioned_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK(isfinite(provisioned_at)),
    UNIQUE(tenant_id,country,descriptor_sha256)
);
CREATE TABLE media.delivery_photo_uploads (
    asset_id uuid PRIMARY KEY REFERENCES media.assets(id) REFERENCES media.upload_sessions(id),
    namespace_id uuid NOT NULL REFERENCES media.delivery_photo_storage_namespaces(id),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK(country='IN'),
    rider_id uuid NOT NULL,
    task_id uuid NOT NULL,
    original_key text NOT NULL CHECK(original_key='tenants/'||tenant_id::text||'/owners/'||rider_id::text||'/media/'||asset_id::text),
    grant_content_type text NOT NULL CHECK(grant_content_type IN('image/png','image/jpeg')),
    grant_size_bytes bigint NOT NULL CHECK(grant_size_bytes BETWEEN 1 AND 10485760),
    grant_checksum_sha256 text NOT NULL CHECK(grant_checksum_sha256 ~ '^[a-f0-9]{64}$' AND grant_checksum_sha256<>repeat('0',64)),
    grant_created_at timestamptz NOT NULL,
    grant_expires_at timestamptz NOT NULL,
    original_version_id text CHECK(octet_length(original_version_id) BETWEEN 1 AND 1024 AND lower(original_version_id)<>'null' AND original_version_id COLLATE "C" ~ '^[!-~]+$'),
    queued_at timestamptz,
    derived_version_id text CHECK(octet_length(derived_version_id) BETWEEN 1 AND 1024 AND lower(derived_version_id)<>'null' AND derived_version_id COLLATE "C" ~ '^[!-~]+$'),
    derived_checksum_sha256 text CHECK(derived_checksum_sha256 ~ '^[a-f0-9]{64}$' AND derived_checksum_sha256<>repeat('0',64)),
    derived_content_type text CHECK(derived_content_type IN('image/png','image/jpeg')),
    derived_size_bytes bigint CHECK(derived_size_bytes BETWEEN 1 AND 10485760),
    sealed_at timestamptz,
    terminal_state text CHECK(terminal_state IN('REJECTED','EXPIRED')),
    terminal_reason text CHECK(terminal_reason ~ '^[A-Z][A-Z0-9_]{2,63}$'),
    closed_at timestamptz,
    CHECK('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[asset_id,namespace_id,tenant_id,rider_id,task_id])),
    CHECK(isfinite(grant_created_at) AND isfinite(grant_expires_at) AND grant_expires_at-grant_created_at BETWEEN interval '1 minute' AND interval '30 minutes'),
    CHECK(CASE WHEN original_version_id IS NULL THEN queued_at IS NULL ELSE queued_at IS NOT NULL AND isfinite(queued_at) AND queued_at>=grant_created_at END),
    CHECK(CASE WHEN derived_version_id IS NULL THEN derived_checksum_sha256 IS NULL AND derived_content_type IS NULL AND derived_size_bytes IS NULL AND sealed_at IS NULL
        ELSE original_version_id IS NOT NULL AND derived_checksum_sha256 IS NOT NULL AND derived_content_type IS NOT NULL AND derived_size_bytes IS NOT NULL
            AND sealed_at IS NOT NULL AND isfinite(sealed_at) AND sealed_at>=queued_at END),
    CHECK(CASE WHEN terminal_state IS NULL THEN terminal_reason IS NULL AND closed_at IS NULL ELSE sealed_at IS NULL AND closed_at IS NOT NULL AND isfinite(closed_at) AND closed_at>=grant_created_at
        AND ((terminal_state='REJECTED' AND terminal_reason IS NOT NULL) OR (terminal_state='EXPIRED' AND terminal_reason IS NULL AND closed_at>=grant_expires_at)) END)
);
REVOKE ALL ON media.delivery_photo_storage_namespaces,media.delivery_photo_uploads FROM PUBLIC;

CREATE FUNCTION media.fence_delivery_photo_storage_scope() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE scope_key bigint;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo scope must be current'; END IF;
    scope_key:=hashtextextended('media-delivery-photo-storage-scope:'||NEW.tenant_id::text||':'||NEW.country,0);
    IF TG_TABLE_NAME='delivery_photo_storage_namespaces' THEN
        IF pg_try_advisory_xact_lock(scope_key) THEN RETURN NEW; END IF;
    ELSIF pg_try_advisory_xact_lock_shared(scope_key) THEN RETURN NEW;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo storage scope is busy';
END $$;

CREATE FUNCTION media.protect_delivery_photo_storage_history() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_TABLE_NAME='delivery_photo_uploads' THEN
        IF TG_OP='INSERT' THEN
            IF current_setting('transaction_isolation')='read committed' AND NEW.original_version_id IS NULL AND NEW.derived_version_id IS NULL AND NEW.closed_at IS NULL
                AND EXISTS(SELECT 1 FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id
                    JOIN media.delivery_photo_storage_namespaces n ON n.id=NEW.namespace_id
                    WHERE a.id=NEW.asset_id AND a.tenant_id=NEW.tenant_id AND a.country=NEW.country AND a.owner_id=NEW.rider_id::text AND a.resource_id=NEW.task_id::text
                    AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL' AND a.status='PENDING' AND a.lifecycle_state='PENDING_UPLOAD' AND a.version=1
                    AND a.object_key=NEW.original_key AND a.content_type=NEW.grant_content_type AND a.size_bytes=NEW.grant_size_bytes AND a.checksum_sha256=NEW.grant_checksum_sha256
                    AND a.created_at=NEW.grant_created_at AND a.upload_expires_at=NEW.grant_expires_at AND a.ready_at IS NULL AND a.processed_at IS NULL
                    AND a.private_processing_version IS NULL AND a.processing_source_sha256 IS NULL
                    AND u.created_at=NEW.grant_created_at AND u.expires_at=NEW.grant_expires_at AND u.completed_at IS NULL
                    AND n.tenant_id=NEW.tenant_id AND n.country=NEW.country AND n.provisioned_at<=NEW.grant_created_at+interval '30 seconds') THEN RETURN NEW; END IF;
        ELSIF TG_OP='UPDATE' AND OLD.sealed_at IS NULL AND OLD.closed_at IS NULL THEN
            IF OLD.original_version_id IS NULL AND NEW.original_version_id IS NOT NULL AND NEW.queued_at IS NOT NULL AND NEW.derived_version_id IS NULL AND NEW.closed_at IS NULL
                AND (to_jsonb(OLD)-ARRAY['original_version_id','queued_at'])=(to_jsonb(NEW)-ARRAY['original_version_id','queued_at']) THEN RETURN NEW; END IF;
            IF OLD.original_version_id IS NOT NULL AND NEW.derived_version_id IS NOT NULL AND NEW.sealed_at IS NOT NULL AND NEW.closed_at IS NULL
                AND (to_jsonb(OLD)-ARRAY['derived_version_id','derived_checksum_sha256','derived_content_type','derived_size_bytes','sealed_at'])=
                    (to_jsonb(NEW)-ARRAY['derived_version_id','derived_checksum_sha256','derived_content_type','derived_size_bytes','sealed_at']) THEN RETURN NEW; END IF;
            IF NEW.closed_at IS NOT NULL AND NEW.terminal_state IS NOT NULL AND NEW.sealed_at IS NULL
                AND (to_jsonb(OLD)-ARRAY['terminal_state','terminal_reason','closed_at'])=(to_jsonb(NEW)-ARRAY['terminal_state','terminal_reason','closed_at']) THEN RETURN NEW; END IF;
        END IF;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo provenance is immutable';
END $$;

CREATE FUNCTION media.protect_bound_delivery_photo_asset() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE b media.delivery_photo_uploads%ROWTYPE;
BEGIN
    IF OLD.purpose='DELIVERY_PHOTO' AND OLD.country='IN' THEN
        IF current_setting('transaction_isolation')<>'read committed' THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo authority must be current'; END IF;
        SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=OLD.id;
        IF FOUND THEN
            IF TG_OP='UPDATE' THEN
                IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
                IF OLD.lifecycle_state='PENDING_UPLOAD' AND OLD.version=1 AND NEW.lifecycle_state='PENDING_SCAN' AND NEW.status='PENDING' AND NEW.version=2
                    AND b.original_version_id IS NOT NULL AND b.queued_at=NEW.updated_at AND NEW.processing_source_sha256=b.grant_checksum_sha256
                    AND (to_jsonb(OLD)-ARRAY['lifecycle_state','status','version','updated_at','processing_source_sha256'])=(to_jsonb(NEW)-ARRAY['lifecycle_state','status','version','updated_at','processing_source_sha256']) THEN RETURN NEW; END IF;
                IF OLD.lifecycle_state='PENDING_SCAN' AND OLD.version=2 AND NEW.lifecycle_state='READY' AND NEW.status='READY' AND NEW.version=3
                    AND b.sealed_at=NEW.ready_at AND NEW.processed_at=b.sealed_at AND NEW.updated_at=b.sealed_at AND NEW.rejected_code IS NULL
                    AND NEW.object_key=b.original_key||'/private-v1/'||b.grant_checksum_sha256 AND NEW.private_processing_version='private-v1'
                    AND NEW.checksum_sha256=b.derived_checksum_sha256 AND NEW.content_type=b.derived_content_type AND NEW.size_bytes=b.derived_size_bytes
                    AND (to_jsonb(OLD)-ARRAY['lifecycle_state','status','version','updated_at','ready_at','processed_at','object_key','private_processing_version','checksum_sha256','content_type','size_bytes'])=
                        (to_jsonb(NEW)-ARRAY['lifecycle_state','status','version','updated_at','ready_at','processed_at','object_key','private_processing_version','checksum_sha256','content_type','size_bytes']) THEN RETURN NEW; END IF;
                IF (OLD.lifecycle_state,OLD.version) IN(('PENDING_UPLOAD',1),('PENDING_SCAN',2)) AND b.closed_at=NEW.updated_at AND NEW.lifecycle_state=b.terminal_state
                    AND NEW.status=(CASE b.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END) AND NEW.version=OLD.version+1
                    AND NEW.rejected_code IS NOT DISTINCT FROM b.terminal_reason
                    AND (to_jsonb(OLD)-ARRAY['lifecycle_state','status','version','updated_at','rejected_code'])=(to_jsonb(NEW)-ARRAY['lifecycle_state','status','version','updated_at','rejected_code']) THEN RETURN NEW; END IF;
                -- Media21 independently requires the exact governed tombstone.
                IF OLD.lifecycle_state='READY' AND NEW.lifecycle_state='DELETED' AND NEW.status='DELETED' AND NEW.version=OLD.version+1
                    AND (to_jsonb(OLD)-ARRAY['lifecycle_state','status','version','updated_at'])=(to_jsonb(NEW)-ARRAY['lifecycle_state','status','version','updated_at']) THEN RETURN NEW; END IF;
            END IF;
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo requires its bound storage lifecycle';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
END $$;

CREATE FUNCTION media.protect_bound_delivery_photo_child() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid; a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; observed timestamptz:=clock_timestamp();
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    SELECT * INTO a FROM media.assets WHERE id=target FOR SHARE NOWAIT;
    IF NOT FOUND THEN
        IF TG_OP='DELETE' THEN RETURN OLD; END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='photo child requires a visible parent';
    END IF;
    IF a.purpose='DELIVERY_PHOTO' AND a.country='IN' THEN
        IF current_setting('transaction_isolation')<>'read committed' THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo child authority must be current'; END IF;
        SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=target;
        IF FOUND THEN
            IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
            IF TG_TABLE_NAME='upload_sessions' AND TG_OP='UPDATE' AND OLD.completed_at IS NULL AND NEW.completed_at=COALESCE(b.sealed_at,b.closed_at)
                AND (to_jsonb(OLD)-'completed_at')=(to_jsonb(NEW)-'completed_at') THEN RETURN NEW; END IF;
            IF TG_TABLE_NAME='processing_jobs' THEN
                IF TG_OP='INSERT' AND a.lifecycle_state='PENDING_SCAN' AND a.version=2 AND b.queued_at IS NOT NULL AND b.closed_at IS NULL
                    AND NEW.asset_id=b.asset_id AND NEW.tenant_id=b.tenant_id AND NEW.country=b.country AND NEW.owner_id=b.rider_id::text
                    AND NEW.attempts=0 AND NEW.completed_at IS NULL AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL THEN RETURN NEW; END IF;
                IF TG_OP='UPDATE' AND OLD.completed_at IS NULL AND
                    (OLD.asset_id,OLD.tenant_id,OLD.country,OLD.owner_id)=(b.asset_id,b.tenant_id,b.country,b.rider_id::text) THEN
                    IF a.lifecycle_state='PENDING_SCAN' AND a.version=2 AND b.sealed_at IS NULL AND b.closed_at IS NULL THEN
                        IF OLD.next_attempt_at<=observed AND (OLD.lease_until IS NULL OR OLD.lease_until<=observed) AND NEW.attempts=OLD.attempts+1
                            AND NEW.lease_token IS NOT NULL AND NEW.lease_until>observed AND NEW.lease_until<=observed+interval '3 minutes'
                            AND (to_jsonb(OLD)-ARRAY['attempts','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['attempts','lease_token','lease_until']) THEN RETURN NEW; END IF;
                        IF OLD.lease_token IS NOT NULL AND OLD.lease_until>observed AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL AND NEW.next_attempt_at>=observed
                            AND (to_jsonb(OLD)-ARRAY['next_attempt_at','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['next_attempt_at','lease_token','lease_until']) THEN RETURN NEW; END IF;
                    END IF;
                    IF OLD.lease_token IS NOT NULL AND OLD.lease_until>observed AND NEW.completed_at=COALESCE(b.sealed_at,b.closed_at) AND NEW.completed_at<=OLD.lease_until
                        AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL AND (to_jsonb(OLD)-ARRAY['completed_at','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['completed_at','lease_token','lease_until']) THEN RETURN NEW; END IF;
                END IF;
            END IF;
            RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage child is protected';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage child authority unavailable';
END $$;

CREATE FUNCTION media.require_delivery_photo_storage_origin() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF EXISTS(SELECT 1 FROM media.delivery_photo_storage_namespaces WHERE tenant_id=NEW.tenant_id AND country=NEW.country)
        AND NOT EXISTS(SELECT 1 FROM media.delivery_photo_uploads WHERE asset_id=NEW.id AND tenant_id=NEW.tenant_id AND country=NEW.country
            AND rider_id::text=NEW.owner_id AND task_id::text=NEW.resource_id AND original_key=NEW.object_key
            AND grant_created_at=NEW.created_at AND grant_expires_at=NEW.upload_expires_at AND grant_checksum_sha256=NEW.checksum_sha256) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo requires provisioned storage provenance';
    END IF; RETURN NULL;
END $$;

REVOKE ALL ON FUNCTION media.fence_delivery_photo_storage_scope(),media.protect_delivery_photo_storage_history(),media.protect_bound_delivery_photo_asset(),media.protect_bound_delivery_photo_child(),media.require_delivery_photo_storage_origin() FROM PUBLIC;
CREATE TRIGGER delivery_photo_namespace_immutable BEFORE UPDATE OR DELETE ON media.delivery_photo_storage_namespaces FOR EACH ROW EXECUTE FUNCTION media.protect_delivery_photo_storage_history();
CREATE TRIGGER delivery_photo_namespace_no_truncate BEFORE TRUNCATE ON media.delivery_photo_storage_namespaces FOR EACH STATEMENT EXECUTE FUNCTION media.protect_delivery_photo_storage_history();
CREATE TRIGGER delivery_photo_origin_immutable BEFORE INSERT OR UPDATE OR DELETE ON media.delivery_photo_uploads FOR EACH ROW EXECUTE FUNCTION media.protect_delivery_photo_storage_history();
CREATE TRIGGER delivery_photo_origin_no_truncate BEFORE TRUNCATE ON media.delivery_photo_uploads FOR EACH STATEMENT EXECUTE FUNCTION media.protect_delivery_photo_storage_history();
CREATE TRIGGER protect_bound_delivery_photo_asset BEFORE UPDATE OR DELETE ON media.assets FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_photo_asset();
CREATE TRIGGER protect_bound_delivery_photo_upload BEFORE INSERT OR UPDATE OR DELETE ON media.upload_sessions FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_photo_child();
CREATE TRIGGER protect_bound_delivery_photo_processing BEFORE INSERT OR UPDATE OR DELETE ON media.processing_jobs FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_photo_child();
CREATE TRIGGER delivery_photo_namespace_scope_fence BEFORE INSERT ON media.delivery_photo_storage_namespaces FOR EACH ROW EXECUTE FUNCTION media.fence_delivery_photo_storage_scope();
CREATE TRIGGER delivery_photo_asset_scope_fence BEFORE INSERT ON media.assets FOR EACH ROW WHEN(NEW.purpose='DELIVERY_PHOTO' AND NEW.country='IN') EXECUTE FUNCTION media.fence_delivery_photo_storage_scope();
CREATE CONSTRAINT TRIGGER delivery_photo_origin_required AFTER INSERT ON media.assets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN(NEW.purpose='DELIVERY_PHOTO' AND NEW.country='IN') EXECUTE FUNCTION media.require_delivery_photo_storage_origin();
CREATE TRIGGER delivery_photo_origin_scope_fence BEFORE INSERT ON media.delivery_photo_uploads FOR EACH ROW EXECUTE FUNCTION media.fence_delivery_photo_storage_scope();
ALTER TABLE media.delivery_photo_storage_namespaces ENABLE ALWAYS TRIGGER delivery_photo_namespace_immutable;
ALTER TABLE media.delivery_photo_storage_namespaces ENABLE ALWAYS TRIGGER delivery_photo_namespace_no_truncate;
ALTER TABLE media.delivery_photo_uploads ENABLE ALWAYS TRIGGER delivery_photo_origin_immutable;
ALTER TABLE media.delivery_photo_uploads ENABLE ALWAYS TRIGGER delivery_photo_origin_no_truncate;
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER protect_bound_delivery_photo_asset;
ALTER TABLE media.upload_sessions ENABLE ALWAYS TRIGGER protect_bound_delivery_photo_upload;
ALTER TABLE media.processing_jobs ENABLE ALWAYS TRIGGER protect_bound_delivery_photo_processing;
ALTER TABLE media.delivery_photo_storage_namespaces ENABLE ALWAYS TRIGGER delivery_photo_namespace_scope_fence;
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER delivery_photo_asset_scope_fence;
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER delivery_photo_origin_required;
ALTER TABLE media.delivery_photo_uploads ENABLE ALWAYS TRIGGER delivery_photo_origin_scope_fence;

CREATE VIEW media.delivery_photo_storage_guards_installed AS
    SELECT count(*)=14 AS installed FROM pg_catalog.pg_trigger t WHERE t.tgenabled='A' AND NOT t.tgisinternal AND (t.tgrelid,t.tgname,t.tgfoid) IN(
        ('media.delivery_photo_storage_namespaces'::regclass,'delivery_photo_namespace_immutable','media.protect_delivery_photo_storage_history()'::regprocedure),
        ('media.delivery_photo_storage_namespaces'::regclass,'delivery_photo_namespace_no_truncate','media.protect_delivery_photo_storage_history()'::regprocedure),
        ('media.delivery_photo_uploads'::regclass,'delivery_photo_origin_immutable','media.protect_delivery_photo_storage_history()'::regprocedure),
        ('media.delivery_photo_uploads'::regclass,'delivery_photo_origin_no_truncate','media.protect_delivery_photo_storage_history()'::regprocedure),
        ('media.assets'::regclass,'protect_bound_delivery_photo_asset','media.protect_bound_delivery_photo_asset()'::regprocedure),
        ('media.upload_sessions'::regclass,'protect_bound_delivery_photo_upload','media.protect_bound_delivery_photo_child()'::regprocedure),
        ('media.processing_jobs'::regclass,'protect_bound_delivery_photo_processing','media.protect_bound_delivery_photo_child()'::regprocedure),
        ('media.delivery_photo_storage_namespaces'::regclass,'delivery_photo_namespace_scope_fence','media.fence_delivery_photo_storage_scope()'::regprocedure),
        ('media.assets'::regclass,'delivery_photo_asset_scope_fence','media.fence_delivery_photo_storage_scope()'::regprocedure),
        ('media.assets'::regclass,'delivery_photo_origin_required','media.require_delivery_photo_storage_origin()'::regprocedure),
        ('media.delivery_photo_uploads'::regclass,'delivery_photo_origin_scope_fence','media.fence_delivery_photo_storage_scope()'::regprocedure),
        ('media.assets'::regclass,'protect_ready_delivery_photo_asset','media.protect_ready_delivery_photo_asset()'::regprocedure),
        ('media.processing_jobs'::regclass,'protect_ready_delivery_photo_processing','media.protect_ready_delivery_photo_processing()'::regprocedure),
        ('media.upload_sessions'::regclass,'protect_unused_delivery_photo_upload','media.protect_unused_delivery_photo_upload()'::regprocedure));
REVOKE ALL ON media.delivery_photo_storage_guards_installed FROM PUBLIC;

CREATE FUNCTION media.delivery_photo_storage_scope_required(p_tenant uuid,p_country text) RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_country<>'IN' THEN RETURN false; END IF;
    IF NOT EXISTS(SELECT 1 FROM media.delivery_photo_storage_guards_installed WHERE installed) THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage guards unavailable'; END IF;
    RETURN EXISTS(SELECT 1 FROM media.delivery_photo_storage_namespaces WHERE tenant_id=p_tenant AND country=p_country);
END $$;
CREATE FUNCTION media.delivery_photo_storage_namespace_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND EXISTS(SELECT 1 FROM media.delivery_photo_storage_guards_installed WHERE installed)
        AND EXISTS(SELECT 1 FROM media.delivery_photo_storage_namespaces WHERE id=p_namespace AND tenant_id=p_tenant AND country=p_country AND descriptor_sha256=p_descriptor);
$$;

CREATE FUNCTION media.create_delivery_photo_upload(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor text,p_type text,p_sha text,p_size bigint,p_created timestamptz,p_expires timestamptz)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE k text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_country='IN' AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_rider,p_task,p_asset,p_namespace])
        AND p_type IN('image/png','image/jpeg') AND p_sha ~ '^[a-f0-9]{64}$' AND p_sha<>repeat('0',64) AND p_size BETWEEN 1 AND 10485760
        AND isfinite(p_created) AND isfinite(p_expires) AND p_created<=clock_timestamp()+interval '30 seconds' AND p_expires>clock_timestamp()
        AND p_expires-p_created BETWEEN interval '1 minute' AND interval '30 minutes') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-origin:'||p_asset::text,0))
        OR NOT media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor) THEN RETURN false; END IF;
    k:='tenants/'||p_tenant::text||'/owners/'||p_rider::text||'/media/'||p_asset::text;
    IF EXISTS(SELECT 1 FROM media.assets WHERE id=p_asset) THEN
        RETURN EXISTS(SELECT 1 FROM media.delivery_photo_uploads b JOIN media.assets a ON a.id=b.asset_id JOIN media.upload_sessions u ON u.id=a.id
            WHERE b.asset_id=p_asset AND b.namespace_id=p_namespace AND b.tenant_id=p_tenant AND b.country=p_country AND b.rider_id=p_rider AND b.task_id=p_task
                AND b.grant_content_type=p_type AND b.grant_size_bytes=p_size AND b.grant_checksum_sha256=p_sha AND b.grant_created_at=p_created AND b.grant_expires_at=p_expires
                AND b.original_version_id IS NULL AND b.closed_at IS NULL AND a.lifecycle_state='PENDING_UPLOAD' AND a.version=1 AND u.completed_at IS NULL);
    END IF;
    INSERT INTO media.assets(id,tenant_id,country,owner_id,resource_id,object_key,purpose,content_type,size_bytes,checksum_sha256,status,classification,lifecycle_state,version,created_at,updated_at,upload_expires_at)
        VALUES(p_asset,p_tenant,p_country,p_rider::text,p_task::text,k,'DELIVERY_PHOTO',p_type,p_size,p_sha,'PENDING','CONFIDENTIAL','PENDING_UPLOAD',1,p_created,p_created,p_expires);
    INSERT INTO media.upload_sessions(id,asset_id,created_at,expires_at) VALUES(p_asset,p_asset,p_created,p_expires);
    INSERT INTO media.delivery_photo_uploads(asset_id,namespace_id,tenant_id,country,rider_id,task_id,original_key,grant_content_type,grant_size_bytes,grant_checksum_sha256,grant_created_at,grant_expires_at)
        VALUES(p_asset,p_namespace,p_tenant,p_country,p_rider,p_task,k,p_type,p_size,p_sha,p_created,p_expires);
    RETURN true;
END $$;

CREATE FUNCTION media.queue_delivery_photo_upload(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor text,p_version text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; observed timestamptz:=clock_timestamp();
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_version IS NULL OR octet_length(p_version) NOT BETWEEN 1 AND 1024 OR lower(p_version)='null' OR p_version COLLATE "C" !~ '^[!-~]+$'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR NOT media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor) THEN RETURN false; END IF;
    SELECT * INTO a FROM media.assets WHERE id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=p_rider::text AND resource_id=p_task::text FOR UPDATE;
    IF NOT FOUND THEN RETURN false; END IF;
    SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=p_asset AND namespace_id=p_namespace FOR UPDATE;
    IF NOT FOUND OR b.tenant_id<>p_tenant OR b.country<>p_country OR b.rider_id<>p_rider OR b.task_id<>p_task OR b.closed_at IS NOT NULL THEN RETURN false; END IF;
    IF a.lifecycle_state='PENDING_SCAN' AND a.version=2 AND b.original_version_id=p_version THEN
        RETURN EXISTS(SELECT 1 FROM media.processing_jobs WHERE asset_id=p_asset AND completed_at IS NULL);
    END IF;
    IF a.lifecycle_state<>'PENDING_UPLOAD' OR a.version<>1 OR b.original_version_id IS NOT NULL OR observed>=b.grant_expires_at THEN RETURN false; END IF;
    UPDATE media.delivery_photo_uploads SET original_version_id=p_version,queued_at=observed WHERE asset_id=p_asset;
    UPDATE media.assets SET lifecycle_state='PENDING_SCAN',version=2,updated_at=observed,processing_source_sha256=b.grant_checksum_sha256 WHERE id=p_asset;
    INSERT INTO media.processing_jobs(asset_id,tenant_id,country,owner_id,next_attempt_at,created_at) VALUES(p_asset,p_tenant,p_country,p_rider::text,observed,observed);
    RETURN true;
END $$;

CREATE FUNCTION media.finish_delivery_photo_upload(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor text,p_token uuid,p_original text,p_derived text,p_sha text,p_type text,p_size bigint)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; j media.processing_jobs%ROWTYPE; observed timestamptz:=clock_timestamp();
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_token<>'00000000-0000-0000-0000-000000000000'::uuid AND octet_length(p_derived) BETWEEN 1 AND 1024
        AND lower(p_derived)<>'null' AND p_derived COLLATE "C" ~ '^[!-~]+$' AND p_sha ~ '^[a-f0-9]{64}$' AND p_sha<>repeat('0',64) AND p_type IN('image/png','image/jpeg') AND p_size BETWEEN 1 AND 10485760) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR NOT media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor) THEN RETURN false; END IF;
    SELECT * INTO a FROM media.assets WHERE id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=p_rider::text AND resource_id=p_task::text FOR UPDATE;
    IF NOT FOUND THEN RETURN false; END IF;
    SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=p_asset AND namespace_id=p_namespace FOR UPDATE;
    IF NOT FOUND OR b.tenant_id<>p_tenant OR b.country<>p_country OR b.rider_id<>p_rider OR b.task_id<>p_task OR b.original_version_id IS DISTINCT FROM p_original OR b.closed_at IS NOT NULL THEN RETURN false; END IF;
    IF b.sealed_at IS NOT NULL THEN RETURN a.lifecycle_state='READY' AND a.version=3 AND b.derived_version_id=p_derived AND b.derived_checksum_sha256=p_sha AND b.derived_content_type=p_type AND b.derived_size_bytes=p_size; END IF;
    SELECT * INTO j FROM media.processing_jobs WHERE asset_id=p_asset FOR UPDATE;
    IF NOT FOUND OR a.lifecycle_state<>'PENDING_SCAN' OR a.version<>2 OR j.tenant_id<>p_tenant OR j.country<>p_country OR j.owner_id<>p_rider::text
        OR j.completed_at IS NOT NULL OR j.lease_token IS DISTINCT FROM p_token OR j.lease_until IS NULL OR j.lease_until<=observed THEN RETURN false; END IF;
    UPDATE media.delivery_photo_uploads SET derived_version_id=p_derived,derived_checksum_sha256=p_sha,derived_content_type=p_type,derived_size_bytes=p_size,sealed_at=observed WHERE asset_id=p_asset;
    UPDATE media.assets SET lifecycle_state='READY',status='READY',version=3,updated_at=observed,ready_at=observed,processed_at=observed,private_processing_version='private-v1',
        object_key=b.original_key||'/private-v1/'||b.grant_checksum_sha256,content_type=p_type,size_bytes=p_size,checksum_sha256=p_sha WHERE id=p_asset;
    UPDATE media.upload_sessions SET completed_at=observed WHERE asset_id=p_asset;
    UPDATE media.processing_jobs SET completed_at=observed,lease_token=NULL,lease_until=NULL WHERE asset_id=p_asset;
    RETURN true;
END $$;

CREATE FUNCTION media.close_delivery_photo_upload(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor text,p_expected bigint,p_token uuid,p_state text,p_reason text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; j media.processing_jobs%ROWTYPE; observed timestamptz:=clock_timestamp();
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_expected IN(1,2) AND ((p_state='REJECTED' AND p_reason ~ '^[A-Z][A-Z0-9_]{2,63}$') OR (p_state='EXPIRED' AND p_reason IS NULL))) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR NOT media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor) THEN RETURN false; END IF;
    SELECT * INTO a FROM media.assets WHERE id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=p_rider::text AND resource_id=p_task::text FOR UPDATE;
    IF NOT FOUND THEN RETURN false; END IF;
    SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=p_asset AND namespace_id=p_namespace FOR UPDATE;
    IF NOT FOUND OR b.tenant_id<>p_tenant OR b.country<>p_country OR b.rider_id<>p_rider OR b.task_id<>p_task OR b.sealed_at IS NOT NULL THEN RETURN false; END IF;
    IF b.closed_at IS NOT NULL THEN RETURN b.terminal_state=p_state AND b.terminal_reason IS NOT DISTINCT FROM p_reason AND a.lifecycle_state=p_state; END IF;
    IF a.version<>p_expected OR (a.lifecycle_state,a.version) NOT IN(('PENDING_UPLOAD',1),('PENDING_SCAN',2)) OR (p_state='EXPIRED' AND observed<b.grant_expires_at) THEN RETURN false; END IF;
    IF p_expected=2 THEN
        SELECT * INTO j FROM media.processing_jobs WHERE asset_id=p_asset FOR UPDATE;
        IF NOT FOUND OR j.completed_at IS NOT NULL OR j.lease_token IS DISTINCT FROM p_token OR j.lease_until IS NULL OR j.lease_until<=observed THEN RETURN false; END IF;
    ELSIF p_token IS NOT NULL THEN RETURN false; END IF;
    UPDATE media.delivery_photo_uploads SET terminal_state=p_state,terminal_reason=p_reason,closed_at=observed WHERE asset_id=p_asset;
    UPDATE media.assets SET lifecycle_state=p_state,status=CASE p_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END,version=version+1,updated_at=observed,rejected_code=p_reason WHERE id=p_asset;
    UPDATE media.upload_sessions SET completed_at=observed WHERE asset_id=p_asset;
    IF p_expected=2 THEN UPDATE media.processing_jobs SET completed_at=observed,lease_token=NULL,lease_until=NULL WHERE asset_id=p_asset; END IF;
    RETURN true;
END $$;

CREATE FUNCTION media.read_delivery_photo_storage(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid)
RETURNS TABLE(namespace_id uuid,descriptor_sha256 text,original_key text,grant_content_type text,grant_size_bytes bigint,grant_checksum_sha256 text,grant_created_at timestamptz,grant_expires_at timestamptz,
    original_version_id text,queued_at timestamptz,derived_version_id text,derived_checksum_sha256 text,derived_content_type text,derived_size_bytes bigint,sealed_at timestamptz,terminal_state text,terminal_reason text,closed_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_country<>'IN' THEN RETURN; END IF;
    IF NOT EXISTS(SELECT 1 FROM media.delivery_photo_storage_guards_installed WHERE installed) THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage guards unavailable'; END IF;
    RETURN QUERY SELECT b.namespace_id,n.descriptor_sha256,b.original_key,b.grant_content_type,b.grant_size_bytes,b.grant_checksum_sha256,b.grant_created_at,b.grant_expires_at,
        b.original_version_id,b.queued_at,b.derived_version_id,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.sealed_at,b.terminal_state,b.terminal_reason,b.closed_at
        FROM media.delivery_photo_uploads b JOIN media.delivery_photo_storage_namespaces n ON n.id=b.namespace_id AND n.tenant_id=b.tenant_id AND n.country=b.country
        WHERE b.asset_id=p_asset AND b.tenant_id=p_tenant AND b.country=p_country AND b.rider_id=p_rider AND b.task_id=p_task;
END $$;

REVOKE ALL ON FUNCTION media.delivery_photo_storage_scope_required(uuid,text),media.delivery_photo_storage_namespace_ready(uuid,text,uuid,text),
    media.create_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz),media.queue_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text),
    media.finish_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,uuid,text,text,text,text,bigint),media.close_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,uuid,text,text),
    media.read_delivery_photo_storage(uuid,text,uuid,uuid,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.delivery_photo_storage_scope_required(uuid,text),media.delivery_photo_storage_namespace_ready(uuid,text,uuid,text),
    media.create_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz),media.queue_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,text),
    media.finish_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,uuid,text,text,text,text,bigint),media.close_delivery_photo_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,uuid,text,text),
    media.read_delivery_photo_storage(uuid,text,uuid,uuid,uuid) TO planext4u_media_runtime;
RESET ROLE;
