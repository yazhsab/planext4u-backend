SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- A committed first claim freezes the fresh PENDING timestamps before the
-- independent journal can accept the attempt. Expiry appends a new lease
-- without changing those receipt inputs or reusing a token.
CREATE TABLE media.bound_signature_restore_recovery_leases (
    token uuid PRIMARY KEY CHECK (token<>'00000000-0000-0000-0000-000000000000'),
    change_id text NOT NULL REFERENCES media.bound_signature_restore_recovery_requests(change_id),
    attempt_number integer NOT NULL CHECK (attempt_number BETWEEN 1 AND 1000000),
    drain_seconds integer NOT NULL CHECK (drain_seconds BETWEEN 1 AND 86400),
    leased_at timestamptz NOT NULL CHECK (isfinite(leased_at)),
    lease_until timestamptz NOT NULL CHECK (isfinite(lease_until) AND lease_until>leased_at),
    pending_authorized_at timestamptz NOT NULL CHECK (isfinite(pending_authorized_at) AND pending_authorized_at<=leased_at),
    pending_cutoff timestamptz NOT NULL CHECK (isfinite(pending_cutoff) AND pending_cutoff<=pending_authorized_at),
    UNIQUE (change_id,attempt_number)
);
REVOKE ALL ON media.bound_signature_restore_recovery_leases FROM PUBLIC,planext4u_admin_runtime,planext4u_media_runtime,
    planext4u_media_bound_erasure_runtime,planext4u_media_bound_restore_recovery_runtime;
CREATE TRIGGER signature_restore_recovery_lease_immutable BEFORE UPDATE OR DELETE
    ON media.bound_signature_restore_recovery_leases FOR EACH ROW
    EXECUTE FUNCTION media.protect_bound_signature_restore_recovery_history();
CREATE TRIGGER signature_restore_recovery_lease_no_truncate BEFORE TRUNCATE
    ON media.bound_signature_restore_recovery_leases FOR EACH STATEMENT
    EXECUTE FUNCTION media.protect_bound_signature_restore_recovery_history();
ALTER TABLE media.bound_signature_restore_recovery_leases ENABLE ALWAYS TRIGGER signature_restore_recovery_lease_immutable;
ALTER TABLE media.bound_signature_restore_recovery_leases ENABLE ALWAYS TRIGGER signature_restore_recovery_lease_no_truncate;

-- Shared restore scope excludes incident advancement/release, and the separate
-- exclusive incident lock serializes recovery authorizations even across assets.
-- Rebuild the immutable prepared reservation from independently owned facts.
CREATE FUNCTION media.lock_bound_signature_restore_recovery_source(
    p_change text,p_observed timestamptz,p_drain_seconds integer
) RETURNS TABLE(request media.bound_signature_restore_recovery_requests,
    incident media.bound_delivery_signature_restore_sessions,item media.bound_delivery_signature_restore_items,
    source_asset media.assets,origin media.delivery_signature_original_uploads,cutoff timestamptz)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    locked record;
    upload media.upload_sessions%ROWTYPE;
    closed_at timestamptz;
    days integer;
    prepared_body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_change ~ '^change-[0-9a-f]{64}$' AND isfinite(p_observed) AND p_observed<=clock_timestamp()
            AND p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR (SELECT count(*) FROM pg_trigger t WHERE t.tgenabled='A'
            AND t.tgrelid='media.bound_signature_restore_recovery_leases'::regclass
            AND t.tgfoid='media.protect_bound_signature_restore_recovery_history()'::regprocedure
            AND t.tgname IN ('signature_restore_recovery_lease_immutable','signature_restore_recovery_lease_no_truncate'))<>2
        THEN RETURN; END IF;

    SELECT r.* INTO request FROM media.bound_signature_restore_recovery_requests r WHERE r.change_id=p_change;
    IF NOT FOUND OR p_observed<request.prepared_at
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-signature-scope:'||
            request.tenant_id::text||':'||request.country,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-signature-restore-recovery-incident:'||
            request.tenant_id::text||':'||request.country||':'||request.namespace_id::text||':'||request.restore_id::text,0))
        THEN RETURN; END IF;
    SELECT r.* INTO incident FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=request.tenant_id AND r.country=request.country AND r.namespace_id=request.namespace_id
        ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR incident.restore_id<>request.restore_id
        OR NOT media.bound_signature_restore_recovery_incident_configured(incident.tenant_id,incident.country,incident.namespace_id,
            incident.descriptor_sha256,incident.journal_id,incident.journal_descriptor_sha256,incident.restore_id,incident.generation,
            incident.checkpoint_sha256,incident.inventory_sha256)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||request.tenant_id::text,0))
        THEN RETURN; END IF;

    days:=configuration.scoped_account_erasure_retention_days(request.tenant_id,request.country,request.rider_id::text,
        request.policy_revision,request.evidence_id,request.catalog_sha256,'media.private_assets');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(request.tenant_id,request.rider_id::text) IS DISTINCT FROM true THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_signature_restore_recovery_scopes s
        WHERE s.namespace_id=request.namespace_id AND s.tenant_id=request.tenant_id AND s.country=request.country AND s.enabled
          AND (s.descriptor_sha256,s.journal_id,s.journal_descriptor_sha256)=
              (incident.descriptor_sha256,incident.journal_id,incident.journal_descriptor_sha256) FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT i.* INTO item FROM media.bound_delivery_signature_restore_items i
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=
            (request.tenant_id,request.country,request.namespace_id,request.restore_id,request.asset_id)
          AND i.owner_id=request.rider_id AND i.verified_sha256 IS NULL AND i.tombstoned_at IS NOT NULL
          AND i.current_provider_sha256 IS NULL AND i.policy_revision<request.policy_revision
          AND i.approval_change_id<>request.change_id AND i.authorized_at<p_observed FOR SHARE NOWAIT;
    IF NOT FOUND OR admin.bound_delivery_signature_restore_recovery_approved(request.tenant_id,request.country,request.rider_id,
        request.change_id,request.policy_revision,request.evidence_id,request.namespace_id,incident.descriptor_sha256,
        request.restore_id,incident.generation,incident.checkpoint_sha256,incident.inventory_sha256,request.asset_id,item.anchor_sha256,
        item.pending_sha256,incident.started_at) IS DISTINCT FROM true THEN RETURN; END IF;
    closed_at:=media.lock_delivery_signature_reference_proof(request.asset_id,request.tenant_id,request.country,request.rider_id,item.task_id);
    IF closed_at IS NULL THEN RETURN; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload_for_restore(request.tenant_id,request.country,
        request.rider_id,item.task_id,request.asset_id,request.namespace_id,incident.descriptor_sha256);
    IF NOT FOUND THEN RETURN; END IF;
    source_asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;

    cutoff:=least(request.retention_cutoff,item.cutoff_at,p_observed-days*interval '24 hours');
    IF (source_asset.status='DELETED' AND source_asset.lifecycle_state='DELETED' AND source_asset.version=4
        AND source_asset.updated_at=item.tombstoned_at AND source_asset.rejected_code IS NULL AND source_asset.ready_at=origin.sealed_at
        AND origin.closed_at IS NULL AND origin.sealed_at IS NOT NULL AND upload.completed_at=origin.sealed_at
        AND origin.provider_version_id=item.provider_version_id AND origin.provider_checksum_sha256=item.provider_checksum_sha256
        AND origin.grant_checksum_sha256=item.provider_checksum_sha256 AND origin.grant_expires_at=item.upload_expires_at
        AND origin.original_key='tenants/'||request.tenant_id::text||'/owners/'||request.rider_id::text||'/media/'||request.asset_id::text
        AND closed_at<=item.last_retained_at AND greatest(item.last_retained_at,origin.grant_expires_at,origin.sealed_at)<=cutoff
        AND origin.grant_expires_at+make_interval(secs=>p_drain_seconds)<=p_observed) IS NOT TRUE THEN RETURN; END IF;
    prepared_body:=jsonb_build_array('P4U_BOUND_SIGNATURE_RESTORE_RECOVERY_RESERVATION_V1',request.tenant_id,request.country,
        request.namespace_id,incident.descriptor_sha256,incident.journal_id,incident.journal_descriptor_sha256,request.restore_id,
        incident.generation,incident.checkpoint_sha256,incident.inventory_sha256,request.asset_id,request.rider_id,item.task_id,
        item.original_change_id,item.approval_change_id,item.policy_revision,item.anchor_sha256,item.pending_sha256,
        origin.original_key,origin.provider_version_id,origin.provider_checksum_sha256,source_asset.content_type,source_asset.size_bytes,3,4,
        extract(epoch FROM origin.grant_created_at),extract(epoch FROM origin.grant_expires_at),extract(epoch FROM origin.sealed_at),
        extract(epoch FROM item.last_retained_at),extract(epoch FROM item.tombstoned_at),extract(epoch FROM closed_at),
        request.change_id,request.policy_revision,request.evidence_id,request.catalog_sha256,extract(epoch FROM request.prepared_at),
        extract(epoch FROM request.retention_cutoff))::text;
    IF request.reservation_record IS DISTINCT FROM prepared_body
        OR request.reservation_sha256 IS DISTINCT FROM encode(sha256(convert_to(prepared_body,'UTF8')),'hex') THEN RETURN; END IF;
    RETURN NEXT;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.lock_bound_signature_restore_recovery_source(text,timestamptz,integer) FROM PUBLIC;

CREATE FUNCTION media.claim_bound_delivery_signature_restore_recovery(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_restore_id uuid,p_generation bigint,p_checkpoint text,p_inventory text,p_asset uuid,p_change text,p_token uuid,p_drain_seconds integer
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    locked record;
    request media.bound_signature_restore_recovery_requests%ROWTYPE;
    incident media.bound_delivery_signature_restore_sessions%ROWTYPE;
    previous media.bound_signature_restore_recovery_leases%ROWTYPE;
    observed timestamptz;
BEGIN
    IF ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_journal,p_restore_id,p_asset,p_token])
        AND p_country IN ('IN','NG') AND p_drain_seconds BETWEEN 1 AND 86400 AND p_change ~ '^change-[0-9a-f]{64}$'
        AND p_descriptor ~ '^[0-9a-f]{64}$' AND p_journal_descriptor ~ '^[0-9a-f]{64}$'
        AND p_generation>0 AND p_checkpoint ~ '^[0-9a-f]{64}$' AND p_inventory ~ '^[0-9a-f]{64}$') IS NOT TRUE
        THEN RETURN NULL; END IF;
    IF NOT EXISTS (SELECT 1 FROM media.bound_signature_restore_recovery_requests r WHERE r.change_id=p_change
        AND (r.tenant_id,r.country,r.namespace_id,r.restore_id,r.asset_id)=(p_tenant,p_country,p_namespace,p_restore_id,p_asset))
        THEN RETURN NULL; END IF;
    observed:=clock_timestamp();
    SELECT * INTO locked FROM media.lock_bound_signature_restore_recovery_source(p_change,observed,p_drain_seconds);
    IF NOT FOUND THEN RETURN NULL; END IF;
    request:=locked.request; incident:=locked.incident;
    IF (incident.descriptor_sha256,incident.journal_id,incident.journal_descriptor_sha256,incident.generation,
        incident.checkpoint_sha256,incident.inventory_sha256) IS DISTINCT FROM
        (p_descriptor,p_journal,p_journal_descriptor,p_generation,p_checkpoint,p_inventory) THEN RETURN NULL; END IF;
    SELECT l.* INTO previous FROM media.bound_signature_restore_recovery_leases l WHERE l.change_id=p_change
        ORDER BY l.attempt_number DESC LIMIT 1 FOR SHARE NOWAIT;
    IF FOUND THEN
        IF previous.drain_seconds<>p_drain_seconds THEN RETURN NULL; END IF;
        IF previous.lease_until>clock_timestamp() THEN
            RETURN CASE WHEN previous.token=p_token THEN p_change ELSE NULL END;
        END IF;
        IF previous.attempt_number>=1000000 THEN RETURN NULL; END IF;
    END IF;
    INSERT INTO media.bound_signature_restore_recovery_leases VALUES(
        p_token,request.change_id,COALESCE(previous.attempt_number,0)+1,p_drain_seconds,observed,observed+interval '90 seconds',
        COALESCE(previous.pending_authorized_at,observed),COALESCE(previous.pending_cutoff,locked.cutoff));
    RETURN request.change_id;
EXCEPTION WHEN lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.claim_bound_delivery_signature_restore_recovery(
    uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_bound_delivery_signature_restore_recovery(
    uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)
    TO planext4u_media_bound_restore_recovery_runtime;

CREATE FUNCTION media.authorize_bound_delivery_signature_restore_recovery(
    p_change text,p_token uuid,p_drain_seconds integer
) RETURNS TABLE(asset_id uuid,tenant_id uuid,country text,owner_id text,task_id uuid,asset_version bigint,
    content_type text,size_bytes bigint,namespace_id uuid,descriptor_sha256 text,journal_namespace_id uuid,journal_descriptor_sha256 text,
    restore_id uuid,source_generation bigint,source_checkpoint_sha256 text,source_inventory_sha256 text,
    original_key text,provider_version_id text,provider_checksum_sha256 text,grant_created_at timestamptz,
    grant_expires_at timestamptz,sealed_at timestamptz,last_retained_at timestamptz,
    original_change_id text,prior_approval_change_id text,prior_policy_revision bigint,prior_pending_sha256 text,
    anchor_sha256 text,authority_change_id text,policy_revision bigint,evidence_id uuid,catalog_fingerprint text,
    pending_authorized_at timestamptz,pending_cutoff timestamptz,authorized_at timestamptz,cutoff timestamptz,lease_until timestamptz,
    reservation_record text,reservation_sha256 text,attempt_record text,attempt_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    lease media.bound_signature_restore_recovery_leases%ROWTYPE;
    request media.bound_signature_restore_recovery_requests%ROWTYPE;
    incident media.bound_delivery_signature_restore_sessions%ROWTYPE;
    item media.bound_delivery_signature_restore_items%ROWTYPE;
    source_asset media.assets%ROWTYPE;
    origin media.delivery_signature_original_uploads%ROWTYPE;
    locked record;
    current_cutoff timestamptz;
    body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_change ~ '^change-[0-9a-f]{64}$' AND p_token<>'00000000-0000-0000-0000-000000000000'::uuid
            AND p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN; END IF;
    SELECT l.* INTO lease FROM media.bound_signature_restore_recovery_leases l
        WHERE l.change_id=p_change AND l.token=p_token AND l.drain_seconds=p_drain_seconds
          AND l.lease_until>clock_timestamp()+interval '15 seconds';
    IF NOT FOUND THEN RETURN; END IF;
    SELECT * INTO locked FROM media.lock_bound_signature_restore_recovery_source(p_change,lease.leased_at,p_drain_seconds);
    IF NOT FOUND THEN RETURN; END IF;
    request:=locked.request; incident:=locked.incident; item:=locked.item; source_asset:=locked.source_asset; origin:=locked.origin;
    current_cutoff:=least(locked.cutoff,lease.pending_cutoff);
    IF (lease.pending_authorized_at>item.authorized_at AND lease.pending_authorized_at>=request.prepared_at
        AND item.last_retained_at<=current_cutoff AND current_cutoff<=lease.leased_at
        AND origin.grant_expires_at+make_interval(secs=>p_drain_seconds)<=lease.pending_authorized_at) IS NOT TRUE THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_signature_restore_recovery_leases l WHERE l.change_id=p_change AND l.token=p_token
        AND l.attempt_number=lease.attempt_number AND l.lease_until>clock_timestamp()+interval '15 seconds'
        AND NOT EXISTS (SELECT 1 FROM media.bound_signature_restore_recovery_leases newer
            WHERE newer.change_id=l.change_id AND newer.attempt_number>l.attempt_number) FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    body:=jsonb_build_array('P4U_BOUND_SIGNATURE_RESTORE_RECOVERY_ATTEMPT_V1',request.reservation_sha256,request.asset_id,p_token,
        lease.attempt_number,p_drain_seconds,request.restore_id,incident.generation,incident.checkpoint_sha256,incident.inventory_sha256,
        item.pending_sha256,request.change_id,request.policy_revision,request.evidence_id,request.catalog_sha256,
        extract(epoch FROM lease.pending_authorized_at),extract(epoch FROM lease.pending_cutoff),extract(epoch FROM lease.leased_at),
        extract(epoch FROM current_cutoff),extract(epoch FROM lease.lease_until))::text;
    RETURN QUERY SELECT request.asset_id,request.tenant_id,request.country,request.rider_id::text,item.task_id,4::bigint,
        source_asset.content_type,source_asset.size_bytes,request.namespace_id,incident.descriptor_sha256,incident.journal_id,
        incident.journal_descriptor_sha256,request.restore_id,incident.generation,incident.checkpoint_sha256,incident.inventory_sha256,
        origin.original_key,origin.provider_version_id,origin.provider_checksum_sha256,origin.grant_created_at,origin.grant_expires_at,
        origin.sealed_at,item.last_retained_at,item.original_change_id,item.approval_change_id,item.policy_revision,item.pending_sha256,
        item.anchor_sha256,request.change_id,request.policy_revision,request.evidence_id,request.catalog_sha256,
        lease.pending_authorized_at,lease.pending_cutoff,lease.leased_at,current_cutoff,lease.lease_until,
        request.reservation_record,request.reservation_sha256,body,encode(sha256(convert_to(body,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.authorize_bound_delivery_signature_restore_recovery(text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.authorize_bound_delivery_signature_restore_recovery(text,uuid,integer)
    TO planext4u_media_bound_restore_recovery_runtime;

-- Journal compare-and-set and its completion verifier follow separately.
-- This migration cannot mark provider execution complete or release serving.
RESET ROLE;
