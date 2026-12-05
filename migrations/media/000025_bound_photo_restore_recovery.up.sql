SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

CREATE TABLE media.bound_photo_restore_recovery_scopes(
    namespace_id uuid PRIMARY KEY REFERENCES media.delivery_photo_storage_namespaces(id),
    tenant_id uuid NOT NULL CHECK(tenant_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    country text NOT NULL CHECK(country='IN'),
    descriptor_sha256 text NOT NULL CHECK(descriptor_sha256 ~ '^[a-f0-9]{64}$' AND descriptor_sha256<>repeat('0',64)),
    journal_id uuid NOT NULL CHECK(journal_id<>namespace_id AND journal_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    journal_descriptor_sha256 text NOT NULL CHECK(journal_descriptor_sha256 ~ '^[a-f0-9]{64}$' AND journal_descriptor_sha256<>repeat('0',64)),
    enabled boolean NOT NULL DEFAULT false
);
CREATE TABLE media.bound_photo_restore_recovery_requests(
    change_id text PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
    tenant_id uuid NOT NULL,country text NOT NULL CHECK(country='IN'),
    namespace_id uuid NOT NULL REFERENCES media.bound_photo_restore_recovery_scopes(namespace_id),
    restore_id uuid NOT NULL,asset_id uuid NOT NULL,rider_id uuid NOT NULL,
    policy_revision bigint NOT NULL CHECK(policy_revision>0),evidence_id uuid NOT NULL,
    catalog_sha256 text NOT NULL CHECK(catalog_sha256 ~ '^[a-f0-9]{64}$' AND catalog_sha256<>repeat('0',64)),
    prepared_at timestamptz NOT NULL CHECK(isfinite(prepared_at)),
    retention_cutoff timestamptz NOT NULL CHECK(isfinite(retention_cutoff) AND retention_cutoff<=prepared_at),
    reservation_record text NOT NULL CHECK(octet_length(reservation_record) BETWEEN 1 AND 16384),
    reservation_sha256 text NOT NULL CHECK(reservation_sha256=encode(sha256(convert_to(reservation_record,'UTF8')),'hex')),
    CHECK('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[tenant_id,restore_id,asset_id,rider_id,evidence_id])),
    UNIQUE(tenant_id,country,namespace_id,restore_id,asset_id),
    FOREIGN KEY(tenant_id,country,namespace_id,restore_id,asset_id)
        REFERENCES media.bound_delivery_photo_restore_items(tenant_id,country,namespace_id,restore_id,asset_id)
);
CREATE TABLE media.bound_photo_restore_recovery_leases(
    token uuid PRIMARY KEY CHECK(token<>'00000000-0000-0000-0000-000000000000'::uuid),
    change_id text NOT NULL REFERENCES media.bound_photo_restore_recovery_requests(change_id),
    attempt_number integer NOT NULL CHECK(attempt_number BETWEEN 1 AND 1000000),
    drain_seconds integer NOT NULL CHECK(drain_seconds BETWEEN 1 AND 86400),
    leased_at timestamptz NOT NULL CHECK(isfinite(leased_at)),
    lease_until timestamptz NOT NULL CHECK(isfinite(lease_until) AND lease_until>leased_at),
    pending_authorized_at timestamptz NOT NULL CHECK(isfinite(pending_authorized_at) AND pending_authorized_at<=leased_at),
    pending_cutoff timestamptz NOT NULL CHECK(isfinite(pending_cutoff) AND pending_cutoff<=pending_authorized_at),
    UNIQUE(change_id,attempt_number)
);
REVOKE ALL ON media.bound_photo_restore_recovery_scopes,media.bound_photo_restore_recovery_requests,media.bound_photo_restore_recovery_leases
    FROM PUBLIC,planext4u_admin_runtime,planext4u_media_runtime,planext4u_media_bound_photo_erasure_runtime,
    planext4u_media_bound_photo_restore_recovery_runtime;

CREATE FUNCTION media.protect_bound_photo_restore_recovery_history() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND TG_TABLE_NAME='bound_photo_restore_recovery_scopes' AND
        (to_jsonb(NEW)-'enabled')=(to_jsonb(OLD)-'enabled') THEN RETURN NEW; END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='bound photo restore recovery history is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_photo_restore_recovery_history() FROM PUBLIC;
DO $$ DECLARE rel text;BEGIN
    FOREACH rel IN ARRAY ARRAY['bound_photo_restore_recovery_scopes','bound_photo_restore_recovery_requests','bound_photo_restore_recovery_leases'] LOOP
        EXECUTE format('CREATE TRIGGER photo_restore_recovery_immutable BEFORE UPDATE OR DELETE ON media.%I FOR EACH ROW EXECUTE FUNCTION media.protect_bound_photo_restore_recovery_history()',rel);
        EXECUTE format('CREATE TRIGGER photo_restore_recovery_no_truncate BEFORE TRUNCATE ON media.%I FOR EACH STATEMENT EXECUTE FUNCTION media.protect_bound_photo_restore_recovery_history()',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER photo_restore_recovery_immutable',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER photo_restore_recovery_no_truncate',rel);
    END LOOP;
END $$;

CREATE FUNCTION media.bound_photo_restore_recovery_ready() RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_photo_restore_guards_ready()
        AND (SELECT count(*)=6 FROM pg_trigger WHERE tgenabled='A'
            AND tgfoid='media.protect_bound_photo_restore_recovery_history()'::regprocedure
            AND tgname IN('photo_restore_recovery_immutable','photo_restore_recovery_no_truncate')
            AND tgrelid IN('media.bound_photo_restore_recovery_scopes'::regclass,'media.bound_photo_restore_recovery_requests'::regclass,'media.bound_photo_restore_recovery_leases'::regclass))
        AND EXISTS(SELECT FROM pg_roles WHERE rolname='planext4u_media_bound_photo_restore_recovery_runtime'
            AND NOT(rolcanlogin OR rolinherit OR rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls));
$$;
REVOKE ALL ON FUNCTION media.bound_photo_restore_recovery_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_photo_restore_recovery_ready() TO planext4u_admin_runtime;

CREATE FUNCTION media.bound_photo_restore_recovery_incident_configured(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_restore uuid,p_generation bigint,p_checkpoint text,p_inventory text
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND media.bound_photo_restore_recovery_ready() AND EXISTS(
        SELECT FROM media.bound_delivery_photo_restore_sessions r JOIN media.bound_photo_restore_recovery_scopes s USING(namespace_id)
        WHERE (r.tenant_id,r.country,r.namespace_id,r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256,r.restore_id,r.generation,r.checkpoint_sha256,r.inventory_sha256)
            =(p_tenant,p_country,p_namespace,p_descriptor,p_journal,p_journal_descriptor,p_restore,p_generation,p_checkpoint,p_inventory)
          AND r.released_at IS NULL AND media.bound_delivery_photo_restore_mapping_matches(r)
          AND s.enabled AND (s.tenant_id,s.country,s.descriptor_sha256,s.journal_id,s.journal_descriptor_sha256)
            =(r.tenant_id,r.country,r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256)
          AND NOT EXISTS(SELECT FROM media.bound_delivery_photo_restore_sessions newer WHERE
            (newer.tenant_id,newer.country,newer.namespace_id)=(r.tenant_id,r.country,r.namespace_id) AND newer.run_order>r.run_order));
$$;
REVOKE ALL ON FUNCTION media.bound_photo_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA media TO planext4u_media_bound_photo_restore_recovery_runtime;
GRANT EXECUTE ON FUNCTION media.bound_photo_restore_recovery_incident_configured(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text)
    TO planext4u_admin_runtime,planext4u_media_bound_photo_restore_recovery_runtime;

-- Hold current policy, independent administrators, every delivery source and
-- the exact restored bundle for the entire caller transaction.
CREATE FUNCTION media.lock_bound_photo_restore_recovery_context(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_namespace uuid,p_descriptor text,p_restore uuid,p_generation bigint,p_checkpoint text,p_inventory text,
    p_asset uuid,p_anchor text,p_prior_pending text,p_observed timestamptz,p_cutoff_cap timestamptz,p_drain integer
) RETURNS TABLE(incident media.bound_delivery_photo_restore_sessions,item media.bound_delivery_photo_restore_items,
    source_asset media.assets,origin media.delivery_photo_uploads,retained timestamptz,cutoff timestamptz)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE upload media.upload_sessions%ROWTYPE; processing media.processing_jobs%ROWTYPE;
    f timestamptz; o timestamptz; c timestamptz; days integer;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country='IN' AND p_revision>0 AND p_generation>0 AND p_drain BETWEEN 0 AND 86400
            AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_rider,p_evidence,p_namespace,p_restore,p_asset])
            AND p_change ~ '^change-[a-f0-9]{64}$' AND p_descriptor ~ '^[a-f0-9]{64}$'
            AND p_catalog ~ '^[a-f0-9]{64}$' AND p_checkpoint ~ '^[a-f0-9]{64}$' AND p_inventory ~ '^[a-f0-9]{64}$'
            AND p_anchor ~ '^[a-f0-9]{64}$' AND p_prior_pending ~ '^[a-f0-9]{64}$'
            AND repeat('0',64)<>ALL(ARRAY[p_descriptor,p_catalog,p_checkpoint,p_inventory,p_anchor,p_prior_pending])
            AND isfinite(p_observed) AND p_observed<=clock_timestamp()
            AND (p_cutoff_cap IS NULL OR isfinite(p_cutoff_cap) AND p_cutoff_cap<=p_observed)) IS NOT TRUE
        OR NOT media.bound_photo_restore_recovery_ready()
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-scope:'||p_tenant::text||':'||p_country,0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-photo-restore-recovery-incident:'||p_tenant::text||':'||p_country||':'||p_namespace::text||':'||p_restore::text,0))
        THEN RETURN; END IF;
    SELECT r.* INTO incident FROM media.bound_delivery_photo_restore_sessions r
        WHERE (r.tenant_id,r.country,r.namespace_id)=(p_tenant,p_country,p_namespace) ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR (incident.restore_id,incident.descriptor_sha256,incident.generation,incident.checkpoint_sha256,incident.inventory_sha256)
            IS DISTINCT FROM (p_restore,p_descriptor,p_generation,p_checkpoint,p_inventory)
        OR NOT media.bound_photo_restore_recovery_incident_configured(p_tenant,p_country,p_namespace,p_descriptor,
            incident.journal_id,incident.journal_descriptor_sha256,p_restore,p_generation,p_checkpoint,p_inventory)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0)) THEN RETURN; END IF;
    IF admin.bound_delivery_photo_restore_recovery_approved(p_tenant,p_country,p_rider,p_change,p_revision,p_evidence,
        p_namespace,p_descriptor,p_restore,p_generation,p_checkpoint,p_inventory,p_asset,p_anchor,p_prior_pending,incident.started_at)
        IS DISTINCT FROM true THEN RETURN; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_rider::text,p_revision,p_evidence,p_catalog,'media.private_assets');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500 OR
        identity.scoped_account_erasure_subject_effective(p_tenant,p_rider::text) IS DISTINCT FROM true THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_photo_restore_recovery_scopes s WHERE s.namespace_id=p_namespace AND s.enabled
        AND (s.tenant_id,s.country,s.descriptor_sha256,s.journal_id,s.journal_descriptor_sha256)
            =(p_tenant,p_country,p_descriptor,incident.journal_id,incident.journal_descriptor_sha256) FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT i.* INTO item FROM media.bound_delivery_photo_restore_items i
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset)
          AND i.owner_id=p_rider AND i.anchor_sha256=p_anchor AND i.pending_sha256=p_prior_pending
          AND i.verified_sha256 IS NULL AND i.current_provider_sha256 IS NULL AND i.tombstoned_at IS NOT NULL
          AND i.policy_revision<p_revision AND i.approval_change_id<>p_change AND i.authorized_at<p_observed FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    f:=fulfillment.lock_unused_delivery_photo_source(p_tenant,p_country,p_rider,item.task_id,item.order_id,item.customer_id,item.used_photo_id,p_asset);
    o:=ordering.lock_unused_delivery_photo_retained_at(p_tenant,p_country,item.customer_id,item.order_id,item.used_photo_id,p_asset);
    c:=commerce.lock_unused_delivery_photo_retained_at(p_tenant,p_country,item.customer_id,item.order_id,item.used_photo_id,p_asset);
    IF f IS NULL OR o IS NULL OR c IS NULL THEN RETURN; END IF;
    SELECT a.* INTO source_asset FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=item.task_id::text FOR UPDATE NOWAIT;
    IF NOT FOUND OR (source_asset.purpose,source_asset.classification,source_asset.status,source_asset.lifecycle_state,source_asset.version)
        IS DISTINCT FROM ('DELIVERY_PHOTO','CONFIDENTIAL','DELETED','DELETED',4::bigint)
        OR source_asset.updated_at<>item.tombstoned_at OR source_asset.rejected_code IS NOT NULL
        OR source_asset.private_processing_version IS DISTINCT FROM 'private-v1' OR source_asset.visual_processing_version IS NOT NULL THEN RETURN; END IF;
    SELECT b.* INTO origin FROM media.delivery_photo_uploads b WHERE b.asset_id=p_asset AND b.namespace_id=p_namespace
        AND (b.tenant_id,b.country,b.rider_id,b.task_id)=(p_tenant,p_country,p_rider,item.task_id) FOR SHARE NOWAIT;
    IF NOT FOUND OR origin.closed_at IS NOT NULL OR origin.sealed_at IS NULL OR
        (origin.original_version_id,origin.grant_checksum_sha256,origin.derived_version_id,origin.derived_checksum_sha256,origin.grant_expires_at)
            IS DISTINCT FROM (item.provider_version_id,item.provider_checksum_sha256,item.derived_version_id,item.derived_sha256,item.upload_expires_at)
        OR (source_asset.created_at,source_asset.upload_expires_at,source_asset.ready_at,source_asset.processed_at,source_asset.processing_source_sha256,
            source_asset.checksum_sha256,source_asset.content_type,source_asset.size_bytes,source_asset.object_key)
            IS DISTINCT FROM (origin.grant_created_at,origin.grant_expires_at,origin.sealed_at,origin.sealed_at,origin.grant_checksum_sha256,
                origin.derived_checksum_sha256,origin.derived_content_type,origin.derived_size_bytes,origin.original_key||'/private-v1/'||origin.grant_checksum_sha256)
        THEN RETURN; END IF;
    SELECT u.* INTO upload FROM media.upload_sessions u WHERE u.id=p_asset AND u.asset_id=p_asset
        AND (u.created_at,u.expires_at,u.completed_at)=(origin.grant_created_at,origin.grant_expires_at,origin.sealed_at) FOR SHARE NOWAIT;
    IF NOT FOUND OR EXISTS(SELECT FROM media.upload_sessions u WHERE u.asset_id=p_asset AND u.id<>p_asset) THEN RETURN; END IF;
    SELECT j.* INTO processing FROM media.processing_jobs j WHERE j.asset_id=p_asset AND j.tenant_id=p_tenant AND j.country=p_country
        AND j.owner_id=p_rider::text AND j.attempts>0 AND j.completed_at>=origin.sealed_at AND isfinite(j.completed_at)
        AND j.lease_token IS NULL AND j.lease_until IS NULL FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    retained:=greatest(f,o,c,origin.grant_expires_at,origin.sealed_at,processing.completed_at);
    cutoff:=least(item.cutoff_at,coalesce(p_cutoff_cap,item.cutoff_at),p_observed-days*interval '24 hours');
    IF retained<>item.last_retained_at OR retained>cutoff OR origin.grant_expires_at+make_interval(secs=>p_drain)>p_observed THEN RETURN; END IF;
    RETURN NEXT;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.lock_bound_photo_restore_recovery_context(
    uuid,text,uuid,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text,timestamptz,timestamptz,integer) FROM PUBLIC;

CREATE FUNCTION media.bound_photo_restore_recovery_reservation_record(
    r media.bound_photo_restore_recovery_requests,s media.bound_delivery_photo_restore_sessions,
    i media.bound_delivery_photo_restore_items,a media.assets,b media.delivery_photo_uploads
) RETURNS text LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT jsonb_build_array('P4U_BOUND_PHOTO_RESTORE_RECOVERY_RESERVATION_V1',r.tenant_id,r.country,r.namespace_id,s.descriptor_sha256,
        s.journal_id,s.journal_descriptor_sha256,r.restore_id,s.generation,s.checkpoint_sha256,s.inventory_sha256,
        r.asset_id,r.rider_id,i.task_id,i.order_id,i.customer_id,i.used_photo_id,i.original_change_id,i.approval_change_id,
        i.policy_revision,i.anchor_sha256,i.pending_sha256,b.original_key,b.original_version_id,b.grant_checksum_sha256,
        b.derived_version_id,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.grant_content_type,b.grant_size_bytes,
        a.private_processing_version,3,4,extract(epoch FROM b.grant_created_at),extract(epoch FROM b.grant_expires_at),
        extract(epoch FROM b.sealed_at),extract(epoch FROM i.last_retained_at),extract(epoch FROM i.tombstoned_at),
        r.change_id,r.policy_revision,r.evidence_id,r.catalog_sha256,extract(epoch FROM r.prepared_at),extract(epoch FROM r.retention_cutoff))::text;
$$;
REVOKE ALL ON FUNCTION media.bound_photo_restore_recovery_reservation_record(
    media.bound_photo_restore_recovery_requests,media.bound_delivery_photo_restore_sessions,media.bound_delivery_photo_restore_items,media.assets,media.delivery_photo_uploads) FROM PUBLIC;

CREATE FUNCTION media.enqueue_bound_delivery_photo_restore_recovery(
    p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_namespace uuid,p_descriptor text,p_restore uuid,p_generation bigint,p_checkpoint text,p_inventory text,p_asset uuid,p_anchor text,p_prior_pending text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE locked record; request media.bound_photo_restore_recovery_requests%ROWTYPE;
    previous media.bound_photo_restore_recovery_requests%ROWTYPE; observed timestamptz; body text;
BEGIN
    IF (p_subject ~ '^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$' AND p_country='IN') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    observed:=clock_timestamp();
    SELECT * INTO locked FROM media.lock_bound_photo_restore_recovery_context(p_tenant,p_country,p_subject::uuid,p_change,p_revision,p_evidence,p_catalog,
        p_namespace,p_descriptor,p_restore,p_generation,p_checkpoint,p_inventory,p_asset,p_anchor,p_prior_pending,observed,NULL,0);
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    SELECT r.* INTO previous FROM media.bound_photo_restore_recovery_requests r WHERE r.change_id=p_change;
    IF FOUND THEN
        body:=media.bound_photo_restore_recovery_reservation_record(previous,locked.incident,locked.item,locked.source_asset,locked.origin);
        RETURN CASE WHEN (previous.tenant_id,previous.country,previous.namespace_id,previous.restore_id,previous.asset_id,
            previous.rider_id,previous.policy_revision,previous.evidence_id,previous.catalog_sha256)
            =(p_tenant,p_country,p_namespace,p_restore,p_asset,p_subject::uuid,p_revision,p_evidence,p_catalog)
            AND previous.reservation_record=body AND previous.reservation_sha256=encode(sha256(convert_to(body,'UTF8')),'hex')
            THEN 'PREPARED' ELSE 'BLOCKED' END;
    END IF;
    request.change_id:=p_change; request.tenant_id:=p_tenant; request.country:=p_country; request.namespace_id:=p_namespace;
    request.restore_id:=p_restore; request.asset_id:=p_asset; request.rider_id:=p_subject::uuid; request.policy_revision:=p_revision;
    request.evidence_id:=p_evidence; request.catalog_sha256:=p_catalog; request.prepared_at:=observed; request.retention_cutoff:=locked.cutoff;
    body:=media.bound_photo_restore_recovery_reservation_record(request,locked.incident,locked.item,locked.source_asset,locked.origin);
    INSERT INTO media.bound_photo_restore_recovery_requests VALUES(p_change,p_tenant,p_country,p_namespace,p_restore,p_asset,p_subject::uuid,
        p_revision,p_evidence,p_catalog,observed,locked.cutoff,body,encode(sha256(convert_to(body,'UTF8')),'hex'));
    RETURN 'PREPARED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_bound_delivery_photo_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_bound_delivery_photo_restore_recovery(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.bound_delivery_photo_restore_recovery_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE WHEN NOT media.bound_photo_restore_recovery_ready() OR NOT EXISTS(
        SELECT FROM media.bound_photo_restore_recovery_scopes s JOIN media.bound_delivery_photo_restore_sessions incident USING(namespace_id)
        WHERE s.namespace_id=r.namespace_id AND s.enabled AND incident.restore_id=r.restore_id AND incident.tenant_id=r.tenant_id
          AND incident.country=r.country AND incident.released_at IS NULL AND NOT EXISTS(
            SELECT FROM media.bound_delivery_photo_restore_sessions newer WHERE (newer.tenant_id,newer.country,newer.namespace_id)
                =(incident.tenant_id,incident.country,incident.namespace_id) AND newer.run_order>incident.run_order)) THEN 'BLOCKED'
        WHEN EXISTS(SELECT FROM media.bound_photo_restore_recovery_leases l WHERE l.change_id=r.change_id AND l.lease_until>clock_timestamp()) THEN 'RUNNING'
        ELSE 'PREPARED' END
    FROM media.bound_photo_restore_recovery_requests r WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.country='IN' AND r.change_id=p_change;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_recovery_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_restore_recovery_status(uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.lock_bound_photo_restore_recovery_source(p_change text,p_observed timestamptz,p_drain integer)
RETURNS TABLE(request media.bound_photo_restore_recovery_requests,incident media.bound_delivery_photo_restore_sessions,
    item media.bound_delivery_photo_restore_items,source_asset media.assets,origin media.delivery_photo_uploads,cutoff timestamptz)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE locked record; body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_change ~ '^change-[a-f0-9]{64}$' AND p_drain BETWEEN 1 AND 86400
            AND isfinite(p_observed) AND p_observed<=clock_timestamp()) IS NOT TRUE THEN RETURN; END IF;
    SELECT r.* INTO request FROM media.bound_photo_restore_recovery_requests r WHERE r.change_id=p_change;
    IF NOT FOUND OR p_observed<request.prepared_at THEN RETURN; END IF;
    SELECT s.* INTO incident FROM media.bound_delivery_photo_restore_sessions s
        WHERE (s.tenant_id,s.country,s.namespace_id,s.restore_id)=(request.tenant_id,request.country,request.namespace_id,request.restore_id);
    IF NOT FOUND THEN RETURN; END IF;
    SELECT i.* INTO item FROM media.bound_delivery_photo_restore_items i
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)
            =(request.tenant_id,request.country,request.namespace_id,request.restore_id,request.asset_id);
    IF NOT FOUND THEN RETURN; END IF;
    SELECT * INTO locked FROM media.lock_bound_photo_restore_recovery_context(request.tenant_id,request.country,request.rider_id,
        request.change_id,request.policy_revision,request.evidence_id,request.catalog_sha256,request.namespace_id,
        incident.descriptor_sha256,request.restore_id,incident.generation,incident.checkpoint_sha256,incident.inventory_sha256,
        request.asset_id,item.anchor_sha256,item.pending_sha256,p_observed,request.retention_cutoff,p_drain);
    IF NOT FOUND THEN RETURN; END IF;
    incident:=locked.incident; item:=locked.item; source_asset:=locked.source_asset; origin:=locked.origin; cutoff:=locked.cutoff;
    body:=media.bound_photo_restore_recovery_reservation_record(request,incident,item,source_asset,origin);
    IF request.reservation_record IS DISTINCT FROM body OR request.reservation_sha256 IS DISTINCT FROM encode(sha256(convert_to(body,'UTF8')),'hex') THEN RETURN; END IF;
    RETURN NEXT;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.lock_bound_photo_restore_recovery_source(text,timestamptz,integer) FROM PUBLIC;

CREATE FUNCTION media.claim_bound_delivery_photo_restore_recovery(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_restore uuid,p_generation bigint,p_checkpoint text,p_inventory text,p_asset uuid,p_change text,p_token uuid,p_drain integer
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE locked record; previous media.bound_photo_restore_recovery_leases%ROWTYPE; observed timestamptz;
BEGIN
    IF ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_journal,p_restore,p_asset,p_token])
        AND p_country='IN' AND p_generation>0 AND p_drain BETWEEN 1 AND 86400 AND p_change ~ '^change-[a-f0-9]{64}$') IS NOT TRUE
        OR NOT EXISTS(SELECT FROM media.bound_photo_restore_recovery_requests r WHERE r.change_id=p_change
            AND (r.tenant_id,r.country,r.namespace_id,r.restore_id,r.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset)) THEN RETURN NULL; END IF;
    observed:=clock_timestamp();
    SELECT * INTO locked FROM media.lock_bound_photo_restore_recovery_source(p_change,observed,p_drain);
    IF NOT FOUND OR ((locked.incident).descriptor_sha256,(locked.incident).journal_id,(locked.incident).journal_descriptor_sha256,
        (locked.incident).generation,(locked.incident).checkpoint_sha256,(locked.incident).inventory_sha256)
        IS DISTINCT FROM (p_descriptor,p_journal,p_journal_descriptor,p_generation,p_checkpoint,p_inventory) THEN RETURN NULL; END IF;
    SELECT l.* INTO previous FROM media.bound_photo_restore_recovery_leases l WHERE l.change_id=p_change ORDER BY l.attempt_number DESC LIMIT 1 FOR SHARE NOWAIT;
    IF FOUND THEN
        IF previous.drain_seconds<>p_drain THEN RETURN NULL; END IF;
        IF previous.lease_until>clock_timestamp() THEN RETURN CASE WHEN previous.token=p_token THEN p_change ELSE NULL END; END IF;
        IF previous.attempt_number>=1000000 THEN RETURN NULL; END IF;
    END IF;
    INSERT INTO media.bound_photo_restore_recovery_leases VALUES(p_token,p_change,coalesce(previous.attempt_number,0)+1,p_drain,
        observed,observed+interval '90 seconds',coalesce(previous.pending_authorized_at,observed),coalesce(previous.pending_cutoff,locked.cutoff));
    RETURN p_change;
EXCEPTION WHEN lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.claim_bound_delivery_photo_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_bound_delivery_photo_restore_recovery(uuid,text,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,uuid,integer)
    TO planext4u_media_bound_photo_restore_recovery_runtime;

CREATE FUNCTION media.authorize_bound_delivery_photo_restore_recovery(p_change text,p_token uuid,p_drain integer)
RETURNS TABLE(asset_id uuid,tenant_id uuid,country text,owner_id text,task_id uuid,order_id uuid,customer_id uuid,used_photo_id uuid,
    asset_version bigint,content_type text,size_bytes bigint,namespace_id uuid,descriptor_sha256 text,journal_namespace_id uuid,journal_descriptor_sha256 text,
    restore_id uuid,source_generation bigint,source_checkpoint_sha256 text,source_inventory_sha256 text,original_key text,
    provider_version_id text,provider_checksum_sha256 text,derived_version_id text,derived_checksum_sha256 text,processing_version text,
    original_content_type text,original_size_bytes bigint,grant_created_at timestamptz,grant_expires_at timestamptz,sealed_at timestamptz,last_retained_at timestamptz,
    original_change_id text,prior_approval_change_id text,prior_policy_revision bigint,prior_pending_sha256 text,anchor_sha256 text,
    authority_change_id text,policy_revision bigint,evidence_id uuid,catalog_fingerprint text,pending_authorized_at timestamptz,pending_cutoff timestamptz,
    authorized_at timestamptz,cutoff timestamptz,lease_until timestamptz,reservation_record text,reservation_sha256 text,attempt_record text,attempt_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE lease media.bound_photo_restore_recovery_leases%ROWTYPE; locked record; body text; current_cutoff timestamptz;
    r media.bound_photo_restore_recovery_requests%ROWTYPE; s media.bound_delivery_photo_restore_sessions%ROWTYPE;
    i media.bound_delivery_photo_restore_items%ROWTYPE; a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_change ~ '^change-[a-f0-9]{64}$' AND p_token<>'00000000-0000-0000-0000-000000000000'::uuid AND p_drain BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN; END IF;
    SELECT l.* INTO lease FROM media.bound_photo_restore_recovery_leases l WHERE l.change_id=p_change AND l.token=p_token
        AND l.drain_seconds=p_drain AND l.lease_until>clock_timestamp()+interval '15 seconds';
    IF NOT FOUND THEN RETURN; END IF;
    SELECT * INTO locked FROM media.lock_bound_photo_restore_recovery_source(p_change,lease.leased_at,p_drain);
    IF NOT FOUND THEN RETURN; END IF;
    r:=locked.request; s:=locked.incident; i:=locked.item; a:=locked.source_asset; b:=locked.origin;
    current_cutoff:=least(locked.cutoff,lease.pending_cutoff);
    IF (lease.pending_authorized_at>i.authorized_at AND lease.pending_authorized_at>=r.prepared_at AND
        i.last_retained_at<=current_cutoff AND current_cutoff<=lease.leased_at
        AND b.grant_expires_at+make_interval(secs=>p_drain)<=lease.pending_authorized_at) IS NOT TRUE THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_photo_restore_recovery_leases l WHERE l.change_id=p_change AND l.token=p_token
        AND l.attempt_number=lease.attempt_number AND l.lease_until>clock_timestamp()+interval '15 seconds'
        AND NOT EXISTS(SELECT FROM media.bound_photo_restore_recovery_leases newer WHERE newer.change_id=l.change_id AND newer.attempt_number>l.attempt_number)
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    body:=jsonb_build_array('P4U_BOUND_PHOTO_RESTORE_RECOVERY_ATTEMPT_V1',r.reservation_sha256,r.asset_id,p_token,lease.attempt_number,p_drain,
        r.restore_id,s.generation,s.checkpoint_sha256,s.inventory_sha256,i.pending_sha256,r.change_id,r.policy_revision,r.evidence_id,r.catalog_sha256,
        extract(epoch FROM lease.pending_authorized_at),extract(epoch FROM lease.pending_cutoff),extract(epoch FROM lease.leased_at),
        extract(epoch FROM current_cutoff),extract(epoch FROM lease.lease_until))::text;
    RETURN QUERY SELECT r.asset_id,r.tenant_id,r.country,r.rider_id::text,i.task_id,i.order_id,i.customer_id,i.used_photo_id,
        4::bigint,a.content_type,a.size_bytes,r.namespace_id,s.descriptor_sha256,s.journal_id,s.journal_descriptor_sha256,
        r.restore_id,s.generation,s.checkpoint_sha256,s.inventory_sha256,b.original_key,b.original_version_id,b.grant_checksum_sha256,
        b.derived_version_id,b.derived_checksum_sha256,i.processing_version,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at,b.sealed_at,
        i.last_retained_at,i.original_change_id,i.approval_change_id,i.policy_revision,i.pending_sha256,i.anchor_sha256,
        r.change_id,r.policy_revision,r.evidence_id,r.catalog_sha256,lease.pending_authorized_at,lease.pending_cutoff,lease.leased_at,current_cutoff,lease.lease_until,
        r.reservation_record,r.reservation_sha256,body,encode(sha256(convert_to(body,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.authorize_bound_delivery_photo_restore_recovery(text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.authorize_bound_delivery_photo_restore_recovery(text,uuid,integer) TO planext4u_media_bound_photo_restore_recovery_runtime;

RESET ROLE;
