SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.bound_delivery_signature_restore_items,media.bound_delivery_signature_restore_sessions IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery signature restore checkpoints prevent downgrade';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION media.authorize_bound_delivery_signature_erasure_job(p_asset uuid,p_token uuid,p_drain_seconds integer)
RETURNS TABLE(asset_id uuid,tenant_id uuid,country text,owner_id text,task_id uuid,asset_version bigint,content_type text,size_bytes bigint,
    namespace_id uuid,descriptor_sha256 text,journal_namespace_id uuid,journal_descriptor_sha256 text,original_key text,provider_version_id text,
    provider_checksum_sha256 text,grant_created_at timestamptz,grant_expires_at timestamptz,sealed_at timestamptz,last_retained_at timestamptz,
    cutoff timestamptz,authorized_at timestamptz,request_id text,authority_change_id text,policy_revision bigint,evidence_id uuid,catalog_fingerprint text,
    reservation_record text,reservation_sha256 text,attempt_record text,attempt_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    req media.bound_delivery_signature_erasure_requests%ROWTYPE;
    job media.bound_delivery_signature_erasure_jobs%ROWTYPE;
    approval media.bound_delivery_signature_erasure_approvals%ROWTYPE;
    source_asset media.assets%ROWTYPE;
    origin media.delivery_signature_original_uploads%ROWTYPE;
    upload media.upload_sessions%ROWTYPE;
    locked record;
    days integer;
    closed_at timestamptz;
    cutoff_at timestamptz;
    body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_asset,p_token]) AND p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    SELECT j.* INTO job FROM media.bound_delivery_signature_erasure_jobs j
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.lease_drain_seconds=p_drain_seconds AND j.completed_at IS NULL;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT r.* INTO STRICT req FROM media.bound_delivery_signature_erasure_requests r WHERE r.change_id=job.request_id;
    IF NOT media.bound_delivery_signature_erasure_ready(req.tenant_id,req.country,req.namespace_id,req.descriptor_sha256,
        req.journal_namespace_id,req.journal_descriptor_sha256) THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||req.tenant_id::text,0));
    SELECT a.* INTO approval FROM media.bound_delivery_signature_erasure_approvals a WHERE a.request_id=req.change_id
        ORDER BY a.policy_revision DESC LIMIT 1;
    IF NOT FOUND THEN RETURN; END IF;
    days:=media.bound_delivery_signature_retention_days(req.tenant_id,req.country,req.rider_id,approval.change_id,
        approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint,req.namespace_id,req.descriptor_sha256);
    IF days IS NULL THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_delivery_signature_erasure_namespaces n WHERE n.namespace_id=req.namespace_id AND n.enabled
        AND n.journal_namespace_id=req.journal_namespace_id AND n.journal_descriptor_sha256=req.journal_descriptor_sha256 FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    closed_at:=media.lock_delivery_signature_reference_proof(p_asset,req.tenant_id,req.country,req.rider_id,job.task_id);
    IF closed_at IS NULL THEN RETURN; END IF;
    cutoff_at:=job.leased_at-days*interval '24 hours';
    IF greatest(closed_at,job.last_retained_at)>cutoff_at
        OR job.grant_expires_at+make_interval(secs=>p_drain_seconds)>job.leased_at THEN RETURN; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload(req.tenant_id,req.country,req.rider_id,job.task_id,
        p_asset,req.namespace_id,req.descriptor_sha256);
    IF NOT FOUND THEN RETURN; END IF;
    source_asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
    IF (source_asset.status='DELETED' AND source_asset.lifecycle_state='DELETED' AND source_asset.version=4
        AND source_asset.updated_at=req.queued_at AND source_asset.rejected_code IS NULL AND source_asset.ready_at=job.sealed_at
        AND source_asset.content_type=job.content_type AND source_asset.size_bytes=job.size_bytes AND origin.closed_at IS NULL
        AND origin.original_key=job.original_key AND origin.provider_version_id=job.provider_version_id
        AND origin.provider_checksum_sha256=job.provider_checksum_sha256 AND origin.grant_created_at=job.grant_created_at
        AND origin.grant_expires_at=job.grant_expires_at AND origin.sealed_at=job.sealed_at AND upload.completed_at=job.sealed_at) IS NOT TRUE THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_delivery_signature_erasure_jobs j WHERE j.asset_id=p_asset AND j.lease_token=p_token
        AND j.completed_at IS NULL AND j.leased_at=job.leased_at AND j.lease_until>clock_timestamp()+interval '15 seconds' FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    body:=jsonb_build_array('P4U_BOUND_SIGNATURE_ATTEMPT_V1',job.reservation_sha256,p_asset,p_token,
        req.change_id,approval.change_id,approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint,
        req.journal_namespace_id,req.journal_descriptor_sha256,extract(epoch FROM job.leased_at),extract(epoch FROM cutoff_at),p_drain_seconds)::text;
    RETURN QUERY SELECT job.asset_id,req.tenant_id,req.country,req.rider_id::text,job.task_id,4::bigint,job.content_type,job.size_bytes,
        req.namespace_id,req.descriptor_sha256,req.journal_namespace_id,req.journal_descriptor_sha256,job.original_key,job.provider_version_id,
        job.provider_checksum_sha256,job.grant_created_at,job.grant_expires_at,job.sealed_at,job.last_retained_at,cutoff_at,job.leased_at,
        req.change_id,approval.change_id,approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint,job.reservation_record,
        job.reservation_sha256,body,encode(sha256(convert_to(body,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN;
END $$;

CREATE OR REPLACE FUNCTION media.claim_bound_delivery_signature_erasure(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text,
    p_token uuid,p_drain_seconds integer)
RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE claimed uuid;
DECLARE observed timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_token<>'00000000-0000-0000-0000-000000000000'::uuid AND p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN NULL; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF NOT media.bound_delivery_signature_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256) THEN RETURN NULL; END IF;
    observed:=clock_timestamp();
    WITH due AS (
        SELECT j.asset_id FROM media.bound_delivery_signature_erasure_jobs j
        JOIN media.bound_delivery_signature_erasure_requests r ON r.change_id=j.request_id
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor_sha256
          AND j.completed_at IS NULL AND j.next_attempt_at<=observed AND (j.lease_until IS NULL OR j.lease_until<=observed)
          AND j.grant_expires_at+make_interval(secs=>p_drain_seconds)<=observed
        ORDER BY j.next_attempt_at,j.asset_id LIMIT 1 FOR UPDATE OF j SKIP LOCKED
    )
    UPDATE media.bound_delivery_signature_erasure_jobs j SET lease_token=p_token,leased_at=observed,lease_drain_seconds=p_drain_seconds,
        lease_until=observed+interval '90 seconds',attempts=least(j.attempts,1000000)+1
        FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id INTO claimed;
    RETURN claimed;
EXCEPTION WHEN unique_violation THEN RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION media.bound_delivery_signature_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text,
    p_journal_namespace uuid,p_journal_descriptor_sha256 text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_signature_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256)
        AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_namespaces n WHERE n.namespace_id=p_namespace AND n.enabled
            AND n.journal_namespace_id=p_journal_namespace AND n.journal_descriptor_sha256=p_journal_descriptor_sha256);
$$;

CREATE OR REPLACE FUNCTION media.bound_delivery_signature_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.delivery_signature_original_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256)
        AND media.unused_delivery_signature_erasure_ready()
        AND COALESCE(has_function_privilege(current_user,
            to_regprocedure('admin.bound_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid,uuid,text)'),'EXECUTE'),false)
        AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_namespaces n WHERE n.namespace_id=p_namespace AND n.enabled)
        AND (SELECT count(*)=8 FROM pg_catalog.pg_trigger t WHERE t.tgenabled='A'
            AND t.tgfoid='media.protect_bound_delivery_signature_erasure_history()'::regprocedure
            AND t.tgname IN ('bound_signature_erasure_immutable','bound_signature_erasure_no_truncate')
            AND t.tgrelid IN ('media.bound_delivery_signature_erasure_namespaces'::regclass,
                'media.bound_delivery_signature_erasure_requests'::regclass,'media.bound_delivery_signature_erasure_approvals'::regclass,
                'media.bound_delivery_signature_erasure_jobs'::regclass));
$$;

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND media.bound_delivery_signature_tombstone_allowed(OLD,NEW) IS TRUE THEN RETURN NEW; END IF;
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

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND media.bound_delivery_signature_tombstone_allowed(OLD,NEW) IS TRUE THEN RETURN NEW; END IF;
    IF OLD.purpose='DELIVERY_SIGNATURE' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND OLD.status='READY' AND OLD.lifecycle_state='READY' AND OLD.version=3
            AND NEW.status='DELETED' AND NEW.lifecycle_state='DELETED' AND NEW.version=4
            AND (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','updated_at'])=
                (to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','updated_at'])
            AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
                JOIN media.unused_delivery_signature_erasure_requests r ON r.change_id=j.request_id
                WHERE j.asset_id=OLD.id AND j.task_id::text=OLD.resource_id AND j.upload_expires_at=OLD.upload_expires_at
                  AND r.tenant_id=OLD.tenant_id AND r.country=OLD.country AND r.rider_id::text=OLD.owner_id
                  AND r.queued_at=NEW.updated_at AND j.attempts=0 AND j.last_status='QUEUED') THEN
            RETURN NEW;
        END IF;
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

CREATE OR REPLACE FUNCTION media.private_delivery_evidence_reference_allowed(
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

CREATE OR REPLACE FUNCTION media.fence_delivery_signature_namespace_scope()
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

CREATE OR REPLACE FUNCTION media.read_delivery_signature_original_storage(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid)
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

CREATE OR REPLACE FUNCTION media.lock_delivery_signature_original_upload(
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

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_signature_child()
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

CREATE OR REPLACE FUNCTION media.enqueue_bound_delivery_signature_erasure(
    p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_namespace uuid,p_descriptor_sha256 text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    rider uuid;
    days integer;
    observed timestamptz;
    cutoff_at timestamptz;
    source_closed_at timestamptz;
    candidate record;
    locked record;
    source_asset media.assets%ROWTYPE;
    origin media.delivery_signature_original_uploads%ROWTYPE;
    upload media.upload_sessions%ROWTYPE;
    namespace media.bound_delivery_signature_erasure_namespaces%ROWTYPE;
    candidates uuid[];
    eligible uuid[]:=ARRAY[]::uuid[];
    retained_at timestamptz[]:=ARRAY[]::timestamptz[];
    source_times timestamptz[]:=ARRAY[]::timestamptz[];
    pending text[];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country IN ('IN','NG') AND p_subject ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
         AND p_subject<>'00000000-0000-0000-0000-000000000000'
         AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_evidence,p_namespace])
         AND p_change ~ '^change-[a-f0-9]{64}$' AND p_revision>0 AND p_catalog ~ '^[a-f0-9]{64}$'
         AND p_descriptor_sha256 ~ '^[a-f0-9]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    rider:=p_subject::uuid;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF NOT media.bound_delivery_signature_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256) THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0));
    days:=media.bound_delivery_signature_retention_days(p_tenant,p_country,rider,p_change,p_revision,p_evidence,p_catalog,
        p_namespace,p_descriptor_sha256);
    IF days IS NULL THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('media-unused-signature-scope:'||p_tenant::text||':'||p_country||':'||p_subject,0));
    SELECT n.* INTO namespace FROM media.bound_delivery_signature_erasure_namespaces n
        WHERE n.namespace_id=p_namespace AND n.enabled FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    IF EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_approvals a WHERE a.change_id=p_change) THEN
        IF EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_approvals a
            JOIN media.bound_delivery_signature_erasure_requests r ON r.change_id=a.request_id
            WHERE a.change_id=p_change AND a.policy_revision=p_revision AND a.evidence_id=p_evidence
              AND a.catalog_fingerprint=p_catalog AND r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider
              AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor_sha256
              AND r.journal_namespace_id=namespace.journal_namespace_id AND r.journal_descriptor_sha256=namespace.journal_descriptor_sha256) THEN
            RETURN 'QUEUED';
        END IF;
        RETURN 'BLOCKED';
    END IF;
    observed:=clock_timestamp();
    cutoff_at:=observed-days*interval '24 hours';
    SELECT ARRAY(SELECT r.change_id FROM media.bound_delivery_signature_erasure_requests r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider AND r.namespace_id=p_namespace
          AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_jobs j
              WHERE j.request_id=r.change_id AND j.completed_at IS NULL) LIMIT 2) INTO pending;
    IF cardinality(pending)>1 THEN RETURN 'BLOCKED'; END IF;
    IF cardinality(pending)=1 THEN
        IF NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_requests r WHERE r.change_id=pending[1]
                AND r.descriptor_sha256=p_descriptor_sha256 AND r.journal_namespace_id=namespace.journal_namespace_id
                AND r.journal_descriptor_sha256=namespace.journal_descriptor_sha256)
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_approvals a
                WHERE a.request_id=pending[1] AND a.policy_revision>=p_revision)
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_jobs j
                WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND j.last_retained_at>cutoff_at) THEN RETURN 'BLOCKED'; END IF;
        INSERT INTO media.bound_delivery_signature_erasure_approvals VALUES(p_change,pending[1],p_revision,p_evidence,p_catalog);
        UPDATE media.bound_delivery_signature_erasure_jobs j SET last_status='QUEUED',next_attempt_at=greatest(observed,j.grant_expires_at)
            WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND (j.lease_until IS NULL OR j.lease_until<=observed);
        RETURN 'QUEUED';
    END IF;
    SELECT ARRAY(SELECT a.id FROM media.assets a JOIN media.delivery_signature_original_uploads b ON b.asset_id=a.id
        WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.owner_id=p_subject AND b.namespace_id=p_namespace
          AND a.purpose='DELIVERY_SIGNATURE' AND a.classification='CONFIDENTIAL' AND a.lifecycle_state='READY' AND a.version=3
          AND b.provider_version_id IS NOT NULL AND b.sealed_at IS NOT NULL AND b.closed_at IS NULL
        ORDER BY a.id LIMIT 33) INTO candidates;
    IF cardinality(candidates) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    FOR candidate IN SELECT b.asset_id,b.task_id FROM media.delivery_signature_original_uploads b
        WHERE b.asset_id=ANY(candidates) ORDER BY b.asset_id LOOP
        source_closed_at:=media.lock_delivery_signature_reference_proof(candidate.asset_id,p_tenant,p_country,rider,candidate.task_id);
        IF source_closed_at IS NULL THEN CONTINUE; END IF;
        SELECT * INTO locked FROM media.lock_delivery_signature_original_upload(p_tenant,p_country,rider,candidate.task_id,
            candidate.asset_id,p_namespace,p_descriptor_sha256);
        IF NOT FOUND THEN CONTINUE; END IF;
        source_asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
        IF (source_asset.status='READY' AND source_asset.lifecycle_state='READY' AND source_asset.version=3
            AND source_asset.rejected_code IS NULL AND origin.closed_at IS NULL AND origin.provider_version_id IS NOT NULL
            AND source_asset.ready_at=origin.sealed_at AND upload.completed_at=origin.sealed_at
            AND source_asset.updated_at>=origin.sealed_at AND isfinite(source_asset.updated_at)
            AND greatest(source_closed_at,source_asset.updated_at,origin.grant_expires_at)<=cutoff_at) IS NOT TRUE THEN CONTINUE; END IF;
        eligible:=array_append(eligible,candidate.asset_id);
        retained_at:=array_append(retained_at,greatest(source_closed_at,source_asset.updated_at,origin.grant_expires_at));
        source_times:=array_append(source_times,source_closed_at);
    END LOOP;
    IF cardinality(eligible)=0 THEN RETURN 'BLOCKED'; END IF;
    INSERT INTO media.bound_delivery_signature_erasure_requests VALUES(p_change,p_tenant,p_country,rider,p_namespace,p_descriptor_sha256,
        namespace.journal_namespace_id,namespace.journal_descriptor_sha256,observed,cardinality(eligible));
    INSERT INTO media.bound_delivery_signature_erasure_approvals VALUES(p_change,p_change,p_revision,p_evidence,p_catalog);
    INSERT INTO media.bound_delivery_signature_erasure_jobs(asset_id,request_id,task_id,original_key,provider_version_id,
        provider_checksum_sha256,content_type,size_bytes,grant_created_at,grant_expires_at,sealed_at,source_updated_at,
        last_retained_at,reservation_record,reservation_sha256,next_attempt_at)
    SELECT a.id,p_change,b.task_id,b.original_key,b.provider_version_id,b.provider_checksum_sha256,a.content_type,a.size_bytes,
        b.grant_created_at,b.grant_expires_at,b.sealed_at,a.updated_at,e.last_retained,m.body,encode(sha256(convert_to(m.body,'UTF8')),'hex'),observed
    FROM unnest(eligible,retained_at,source_times) AS e(asset_id,last_retained,source_closed)
    JOIN media.assets a ON a.id=e.asset_id JOIN media.delivery_signature_original_uploads b ON b.asset_id=a.id
    CROSS JOIN LATERAL (SELECT jsonb_build_array('P4U_BOUND_SIGNATURE_RESERVATION_V1',p_change,p_tenant,p_country,rider,
        a.id,b.task_id,p_namespace,p_descriptor_sha256,namespace.journal_namespace_id,namespace.journal_descriptor_sha256,
        b.original_key,b.provider_version_id,b.provider_checksum_sha256,a.content_type,a.size_bytes,3,4,
        extract(epoch FROM b.grant_created_at),extract(epoch FROM b.grant_expires_at),extract(epoch FROM b.sealed_at),
        extract(epoch FROM a.updated_at),extract(epoch FROM e.source_closed),extract(epoch FROM e.last_retained),
        extract(epoch FROM observed),p_revision,p_evidence,p_catalog,extract(epoch FROM cutoff_at))::text AS body) m;
    UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=observed WHERE a.id=ANY(eligible);
    RETURN 'QUEUED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;

CREATE OR REPLACE FUNCTION media.bound_delivery_signature_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE
        WHEN count(*)<>r.asset_count THEN 'BLOCKED'
        WHEN count(*) FILTER (WHERE j.completed_at IS NOT NULL)=r.asset_count THEN 'VERIFIED'
        WHEN bool_or(j.lease_until>clock_timestamp()) THEN 'RUNNING'
        WHEN bool_or(j.last_status='BLOCKED') THEN 'BLOCKED'
        WHEN bool_or(j.last_status='RETRY') THEN 'RETRY'
        ELSE 'QUEUED'
    END
    FROM media.bound_delivery_signature_erasure_approvals a
    JOIN media.bound_delivery_signature_erasure_requests r ON r.change_id=a.request_id
    JOIN media.bound_delivery_signature_erasure_jobs j ON j.request_id=r.change_id
    WHERE r.tenant_id=p_tenant AND r.country=p_country AND a.change_id=p_change
    GROUP BY r.asset_count;
$$;

DROP FUNCTION media.finish_bound_delivery_signature_restore(uuid,text,uuid,text,uuid);
DROP FUNCTION media.reapply_bound_delivery_signature_restore_asset(uuid,text,uuid,text,uuid,uuid,text,timestamptz);
DROP FUNCTION media.begin_bound_delivery_signature_restore(uuid,text,uuid,text,uuid,text,bigint,text,text,jsonb,uuid);
DROP FUNCTION media.lock_delivery_signature_original_upload_for_restore(uuid,text,uuid,uuid,uuid,uuid,text);
DROP FUNCTION media.bound_delivery_signature_restore_tombstone_allowed(media.assets,media.assets);
DROP FUNCTION media.bound_delivery_signature_restore_mapping_matches(media.bound_delivery_signature_restore_sessions);
DROP FUNCTION media.bound_delivery_signature_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid);
DROP FUNCTION media.bound_delivery_signature_restore_required_scopes();
DROP FUNCTION media.bound_delivery_signature_restore_scope_available(uuid,text);
DROP TABLE media.bound_delivery_signature_restore_items,media.bound_delivery_signature_restore_sessions,media.bound_delivery_signature_restore_fences;
DROP FUNCTION media.protect_bound_delivery_signature_restore_history();

RESET ROLE;
