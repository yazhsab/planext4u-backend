SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE TABLE media.bound_signature_restore_recovery_scopes (
    namespace_id uuid PRIMARY KEY REFERENCES media.delivery_signature_storage_namespaces(id),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    descriptor_sha256 text NOT NULL CHECK (descriptor_sha256 ~ '^[0-9a-f]{64}$' AND descriptor_sha256<>repeat('0',64)),
    journal_id uuid NOT NULL CHECK (journal_id<>namespace_id AND journal_id<>'00000000-0000-0000-0000-000000000000'),
    journal_descriptor_sha256 text NOT NULL CHECK (journal_descriptor_sha256 ~ '^[0-9a-f]{64}$' AND journal_descriptor_sha256<>repeat('0',64)),
    enabled boolean NOT NULL DEFAULT false
);

CREATE TABLE media.bound_signature_restore_recovery_requests (
    change_id text PRIMARY KEY CHECK (change_id ~ '^change-[0-9a-f]{64}$'),
    tenant_id uuid NOT NULL,
    country text NOT NULL,
    namespace_id uuid NOT NULL REFERENCES media.bound_signature_restore_recovery_scopes(namespace_id),
    restore_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    rider_id uuid NOT NULL,
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_sha256 text NOT NULL CHECK (catalog_sha256 ~ '^[0-9a-f]{64}$'),
    prepared_at timestamptz NOT NULL CHECK (isfinite(prepared_at)),
    retention_cutoff timestamptz NOT NULL CHECK (isfinite(retention_cutoff) AND retention_cutoff<=prepared_at),
    reservation_record text NOT NULL CHECK (octet_length(reservation_record) BETWEEN 1 AND 8192),
    reservation_sha256 text NOT NULL CHECK (reservation_sha256=encode(sha256(convert_to(reservation_record,'UTF8')),'hex')),
    UNIQUE (tenant_id,country,namespace_id,restore_id,asset_id),
    FOREIGN KEY (tenant_id,country,namespace_id,restore_id,asset_id)
        REFERENCES media.bound_delivery_signature_restore_items(tenant_id,country,namespace_id,restore_id,asset_id)
);
REVOKE ALL ON media.bound_signature_restore_recovery_scopes,media.bound_signature_restore_recovery_requests
    FROM PUBLIC,planext4u_admin_runtime,planext4u_media_runtime,planext4u_media_bound_erasure_runtime,
    planext4u_media_bound_restore_recovery_runtime;

CREATE FUNCTION media.protect_bound_signature_restore_recovery_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND TG_TABLE_NAME='bound_signature_restore_recovery_scopes'
        AND to_jsonb(NEW)-'enabled'=to_jsonb(OLD)-'enabled' THEN RETURN NEW; END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery signature restore recovery history is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_signature_restore_recovery_history() FROM PUBLIC;

DO $$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['bound_signature_restore_recovery_scopes','bound_signature_restore_recovery_requests'] LOOP
        EXECUTE format('CREATE TRIGGER signature_restore_recovery_immutable BEFORE UPDATE OR DELETE ON media.%I
            FOR EACH ROW EXECUTE FUNCTION media.protect_bound_signature_restore_recovery_history()',relation);
        EXECUTE format('CREATE TRIGGER signature_restore_recovery_no_truncate BEFORE TRUNCATE ON media.%I
            FOR EACH STATEMENT EXECUTE FUNCTION media.protect_bound_signature_restore_recovery_history()',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER signature_restore_recovery_immutable',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER signature_restore_recovery_no_truncate',relation);
    END LOOP;
END $$;

-- Configuration reports the independently opted-in owner scope. It conveys
-- no execution authority and does not expose an asset, object key or receipt.
CREATE FUNCTION media.bound_signature_restore_recovery_incident_configured(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_restore_id uuid,p_generation bigint,p_checkpoint text,p_inventory text
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (
        SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
        JOIN media.bound_signature_restore_recovery_scopes s ON s.namespace_id=r.namespace_id
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor
          AND r.journal_id=p_journal AND r.journal_descriptor_sha256=p_journal_descriptor AND r.restore_id=p_restore_id
          AND r.generation=p_generation AND r.checkpoint_sha256=p_checkpoint AND r.inventory_sha256=p_inventory
          AND r.released_at IS NULL
          AND (s.tenant_id,s.country,s.descriptor_sha256,s.journal_id,s.journal_descriptor_sha256)=
              (r.tenant_id,r.country,r.descriptor_sha256,r.journal_id,r.journal_descriptor_sha256)
          AND s.enabled AND media.bound_delivery_signature_restore_mapping_matches(r)
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
              WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                AND newer.run_order>r.run_order))
      AND (SELECT count(*) FROM pg_trigger WHERE tgenabled='A'
            AND tgfoid='media.protect_bound_signature_restore_recovery_history()'::regprocedure
            AND tgrelid IN ('media.bound_signature_restore_recovery_scopes'::regclass,
                'media.bound_signature_restore_recovery_requests'::regclass))=4
      AND (SELECT count(*) FROM pg_trigger WHERE tgenabled='A'
            AND tgfoid='media.protect_bound_delivery_signature_restore_history()'::regprocedure
            AND tgrelid IN ('media.bound_delivery_signature_restore_sessions'::regclass,
                'media.bound_delivery_signature_restore_items'::regclass))=4;
$$;
REVOKE ALL ON FUNCTION media.bound_signature_restore_recovery_incident_configured(
    uuid,text,uuid,text,uuid,text,uuid,bigint,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA media TO planext4u_media_bound_restore_recovery_runtime;
GRANT EXECUTE ON FUNCTION media.bound_signature_restore_recovery_incident_configured(
    uuid,text,uuid,text,uuid,text,uuid,bigint,text,text)
    TO planext4u_admin_runtime,planext4u_media_bound_restore_recovery_runtime;

CREATE FUNCTION media.enqueue_bound_delivery_signature_restore_recovery(
    p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_namespace uuid,p_descriptor text,p_restore_id uuid,p_generation bigint,p_checkpoint text,p_inventory text,
    p_asset uuid,p_anchor text,p_prior_pending text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    rider uuid;
    session media.bound_delivery_signature_restore_sessions%ROWTYPE;
    item media.bound_delivery_signature_restore_items%ROWTYPE;
    source_asset media.assets%ROWTYPE;
    origin media.delivery_signature_original_uploads%ROWTYPE;
    upload media.upload_sessions%ROWTYPE;
    existing media.bound_signature_restore_recovery_requests%ROWTYPE;
    locked record;
    days integer;
    closed_at timestamptz;
    observed timestamptz;
    cutoff_at timestamptz;
    body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country IN ('IN','NG') AND p_subject ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
            AND p_subject<>'00000000-0000-0000-0000-000000000000'
            AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_evidence,p_namespace,p_restore_id,p_asset])
            AND p_change ~ '^change-[0-9a-f]{64}$' AND p_revision>0 AND p_generation>0
            AND p_descriptor ~ '^[0-9a-f]{64}$' AND p_checkpoint ~ '^[0-9a-f]{64}$'
            AND p_inventory ~ '^[0-9a-f]{64}$' AND p_anchor ~ '^[0-9a-f]{64}$'
            AND p_prior_pending ~ '^[0-9a-f]{64}$' AND p_catalog ~ '^[0-9a-f]{64}$'
            AND repeat('0',64)<>ALL(ARRAY[p_descriptor,p_checkpoint,p_inventory,p_anchor,p_prior_pending,p_catalog])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-signature-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    rider:=p_subject::uuid;
    SELECT r.* INTO session FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR (session.restore_id,session.generation,session.checkpoint_sha256,session.inventory_sha256)
            IS DISTINCT FROM (p_restore_id,p_generation,p_checkpoint,p_inventory)
        OR NOT media.bound_signature_restore_recovery_incident_configured(p_tenant,p_country,p_namespace,p_descriptor,
            session.journal_id,session.journal_descriptor_sha256,p_restore_id,p_generation,p_checkpoint,p_inventory)
        THEN RETURN 'BLOCKED'; END IF;

    IF admin.bound_delivery_signature_restore_recovery_approved(p_tenant,p_country,rider,p_change,p_revision,p_evidence,
        p_namespace,p_descriptor,p_restore_id,p_generation,p_checkpoint,p_inventory,p_asset,p_anchor,p_prior_pending,
        session.started_at) IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0)) THEN RETURN 'BLOCKED'; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'media.private_assets');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_subject) IS DISTINCT FROM true THEN RETURN 'BLOCKED'; END IF;

    PERFORM 1 FROM media.bound_signature_restore_recovery_scopes s WHERE s.namespace_id=p_namespace
        AND s.tenant_id=p_tenant AND s.country=p_country AND s.descriptor_sha256=p_descriptor AND s.enabled
        AND s.journal_id=session.journal_id AND s.journal_descriptor_sha256=session.journal_descriptor_sha256 FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    SELECT i.* INTO item FROM media.bound_delivery_signature_restore_items i
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=(p_tenant,p_country,p_namespace,p_restore_id,p_asset)
          AND i.owner_id=rider AND i.anchor_sha256=p_anchor AND i.pending_sha256=p_prior_pending
          AND i.verified_sha256 IS NULL AND i.tombstoned_at IS NOT NULL AND i.current_provider_sha256 IS NULL
          AND i.policy_revision<p_revision AND i.approval_change_id<>p_change FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;

    closed_at:=media.lock_delivery_signature_reference_proof(p_asset,p_tenant,p_country,rider,item.task_id);
    IF closed_at IS NULL THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload_for_restore(p_tenant,p_country,rider,item.task_id,
        p_asset,p_namespace,p_descriptor);
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    source_asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
    observed:=clock_timestamp();
    cutoff_at:=least(item.cutoff_at,observed-days*interval '24 hours');
    IF (source_asset.status='DELETED' AND source_asset.lifecycle_state='DELETED' AND source_asset.version=4
        AND source_asset.updated_at=item.tombstoned_at AND source_asset.rejected_code IS NULL AND source_asset.ready_at=origin.sealed_at
        AND origin.closed_at IS NULL AND origin.sealed_at IS NOT NULL AND upload.completed_at=origin.sealed_at
        AND origin.provider_version_id=item.provider_version_id AND origin.provider_checksum_sha256=item.provider_checksum_sha256
        AND origin.grant_checksum_sha256=item.provider_checksum_sha256 AND origin.grant_expires_at=item.upload_expires_at
        AND origin.original_key='tenants/'||p_tenant::text||'/owners/'||p_subject||'/media/'||p_asset::text
        AND closed_at<=item.last_retained_at
        AND greatest(item.last_retained_at,origin.grant_expires_at,origin.sealed_at)<=cutoff_at) IS NOT TRUE
        THEN RETURN 'BLOCKED'; END IF;

    SELECT r.* INTO existing FROM media.bound_signature_restore_recovery_requests r WHERE r.change_id=p_change;
    IF FOUND THEN
        RETURN CASE WHEN (existing.tenant_id,existing.country,existing.namespace_id,existing.restore_id,existing.asset_id,
                          existing.rider_id,existing.policy_revision,existing.evidence_id,existing.catalog_sha256)
            =(p_tenant,p_country,p_namespace,p_restore_id,p_asset,rider,p_revision,p_evidence,p_catalog)
            THEN 'PREPARED' ELSE 'BLOCKED' END;
    END IF;
    body:=jsonb_build_array('P4U_BOUND_SIGNATURE_RESTORE_RECOVERY_RESERVATION_V1',p_tenant,p_country,p_namespace,p_descriptor,
        session.journal_id,session.journal_descriptor_sha256,p_restore_id,p_generation,p_checkpoint,p_inventory,p_asset,rider,
        item.task_id,item.original_change_id,item.approval_change_id,item.policy_revision,p_anchor,p_prior_pending,
        origin.original_key,origin.provider_version_id,origin.provider_checksum_sha256,source_asset.content_type,source_asset.size_bytes,3,4,
        extract(epoch FROM origin.grant_created_at),extract(epoch FROM origin.grant_expires_at),extract(epoch FROM origin.sealed_at),
        extract(epoch FROM item.last_retained_at),extract(epoch FROM item.tombstoned_at),extract(epoch FROM closed_at),
        p_change,p_revision,p_evidence,p_catalog,extract(epoch FROM observed),extract(epoch FROM cutoff_at))::text;
    INSERT INTO media.bound_signature_restore_recovery_requests VALUES(p_change,p_tenant,p_country,p_namespace,p_restore_id,
        p_asset,rider,p_revision,p_evidence,p_catalog,observed,cutoff_at,body,encode(sha256(convert_to(body,'UTF8')),'hex'));
    RETURN 'PREPARED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_bound_delivery_signature_restore_recovery(
    uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_bound_delivery_signature_restore_recovery(
    uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,bigint,text,text,uuid,text,text) TO planext4u_admin_runtime;

-- A reservation is prepared authority history. This migration adds no
-- lease, provider operation, journal writer, or release path.
CREATE FUNCTION media.bound_delivery_signature_restore_recovery_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT 'PREPARED'::text FROM media.bound_signature_restore_recovery_requests r
    WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.change_id=p_change;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_recovery_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_signature_restore_recovery_status(uuid,text,text) TO planext4u_admin_runtime;

RESET ROLE;
