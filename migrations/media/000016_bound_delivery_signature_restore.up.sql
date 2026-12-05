SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- One versioned sentinel per provisioned tenant/country lets a SERIALIZABLE
-- Fulfillment writer reject a pre-quarantine snapshot without changing assets.
CREATE TABLE media.bound_delivery_signature_restore_fences (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision>=0),
    PRIMARY KEY (tenant_id,country)
);
INSERT INTO media.bound_delivery_signature_restore_fences(tenant_id,country)
    SELECT DISTINCT tenant_id,country FROM media.delivery_signature_storage_namespaces;

CREATE TABLE media.bound_delivery_signature_restore_sessions (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    namespace_id uuid NOT NULL,
    descriptor_sha256 text NOT NULL CHECK (descriptor_sha256 ~ '^[0-9a-f]{64}$'),
    journal_id uuid NOT NULL,
    journal_descriptor_sha256 text NOT NULL CHECK (journal_descriptor_sha256 ~ '^[0-9a-f]{64}$'),
    generation bigint NOT NULL CHECK (generation>0),
    restore_id uuid NOT NULL,
    run_order bigint GENERATED ALWAYS AS IDENTITY,
    checkpoint_sha256 text NOT NULL CHECK (checkpoint_sha256 ~ '^[0-9a-f]{64}$'),
    inventory_sha256 text NOT NULL CHECK (inventory_sha256 ~ '^[0-9a-f]{64}$'),
    manifest_sha256 text NOT NULL CHECK (manifest_sha256 ~ '^[0-9a-f]{64}$'),
    asset_count integer NOT NULL CHECK (asset_count BETWEEN 0 AND 5461),
    started_at timestamptz NOT NULL CHECK (isfinite(started_at)),
    released_at timestamptz CHECK (isfinite(released_at) AND released_at>=started_at),
    PRIMARY KEY (tenant_id,country,namespace_id,restore_id),
    UNIQUE (run_order)
);
CREATE TABLE media.bound_delivery_signature_restore_items (
    tenant_id uuid NOT NULL,
    country text NOT NULL,
    namespace_id uuid NOT NULL,
    restore_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    task_id uuid NOT NULL,
    original_change_id text NOT NULL CHECK (original_change_id ~ '^change-[0-9a-f]{64}$'),
    provider_version_id text NOT NULL CHECK (octet_length(provider_version_id) BETWEEN 1 AND 1024
        AND provider_version_id<>'null' AND provider_version_id ~ '^[A-Za-z0-9+._=/-]+$'),
    provider_checksum_sha256 text NOT NULL CHECK (provider_checksum_sha256 ~ '^[0-9a-f]{64}$'),
    upload_expires_at timestamptz NOT NULL CHECK (isfinite(upload_expires_at)),
    last_retained_at timestamptz NOT NULL CHECK (isfinite(last_retained_at) AND last_retained_at>=upload_expires_at),
    anchor_sha256 text NOT NULL CHECK (anchor_sha256 ~ '^[0-9a-f]{64}$'),
    approval_change_id text NOT NULL CHECK (approval_change_id ~ '^change-[0-9a-f]{64}$'),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_sha256 text NOT NULL CHECK (catalog_sha256 ~ '^[0-9a-f]{64}$'),
    authorized_at timestamptz NOT NULL CHECK (isfinite(authorized_at)),
    cutoff_at timestamptz NOT NULL CHECK (isfinite(cutoff_at) AND last_retained_at<=cutoff_at AND cutoff_at<=authorized_at),
    pending_sha256 text NOT NULL CHECK (pending_sha256 ~ '^[0-9a-f]{64}$'),
    verified_sha256 text CHECK (verified_sha256 ~ '^[0-9a-f]{64}$' AND verified_sha256<>pending_sha256),
    tombstoned_at timestamptz CHECK (isfinite(tombstoned_at)),
    current_provider_sha256 text CHECK (current_provider_sha256 ~ '^[0-9a-f]{64}$'),
    provider_observed_at timestamptz CHECK (isfinite(provider_observed_at)),
    CHECK ((current_provider_sha256 IS NULL AND provider_observed_at IS NULL)
        OR (current_provider_sha256 IS NOT NULL AND provider_observed_at IS NOT NULL AND verified_sha256 IS NOT NULL AND tombstoned_at IS NOT NULL)),
    PRIMARY KEY (tenant_id,country,namespace_id,restore_id,asset_id),
    FOREIGN KEY (tenant_id,country,namespace_id,restore_id)
        REFERENCES media.bound_delivery_signature_restore_sessions(tenant_id,country,namespace_id,restore_id)
);
CREATE INDEX bound_signature_restore_scope_order_idx
    ON media.bound_delivery_signature_restore_sessions(tenant_id,country,namespace_id,run_order DESC);
CREATE INDEX bound_signature_restore_asset_idx ON media.bound_delivery_signature_restore_items(asset_id);
REVOKE ALL ON media.bound_delivery_signature_restore_fences,media.bound_delivery_signature_restore_sessions,media.bound_delivery_signature_restore_items
    FROM PUBLIC,planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_erasure_runtime;

CREATE FUNCTION media.protect_bound_delivery_signature_restore_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' THEN
        IF TG_TABLE_NAME='bound_delivery_signature_restore_sessions' THEN
            IF OLD.released_at IS NULL AND NEW.released_at IS NOT NULL
                AND (to_jsonb(NEW)-'released_at')=(to_jsonb(OLD)-'released_at') THEN RETURN NEW; END IF;
        ELSIF (to_jsonb(NEW)-ARRAY['tombstoned_at','current_provider_sha256','provider_observed_at'])=
            (to_jsonb(OLD)-ARRAY['tombstoned_at','current_provider_sha256','provider_observed_at'])
            AND (OLD.tombstoned_at IS NULL OR OLD.tombstoned_at=NEW.tombstoned_at)
            AND (OLD.current_provider_sha256 IS NULL OR
                (OLD.current_provider_sha256=NEW.current_provider_sha256 AND OLD.provider_observed_at=NEW.provider_observed_at)) THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery signature restore history is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_delivery_signature_restore_history() FROM PUBLIC;
DO $$
DECLARE rel text;
BEGIN
    FOREACH rel IN ARRAY ARRAY['bound_delivery_signature_restore_sessions','bound_delivery_signature_restore_items'] LOOP
        EXECUTE format('CREATE TRIGGER bound_signature_restore_immutable BEFORE UPDATE OR DELETE ON media.%I
            FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_signature_restore_history()',rel);
        EXECUTE format('CREATE TRIGGER bound_signature_restore_no_truncate BEFORE TRUNCATE ON media.%I
            FOR EACH STATEMENT EXECUTE FUNCTION media.protect_bound_delivery_signature_restore_history()',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_signature_restore_immutable',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_signature_restore_no_truncate',rel);
    END LOOP;
END $$;

CREATE FUNCTION media.bound_delivery_signature_restore_scope_available(p_tenant uuid,p_country text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF (p_tenant<>'00000000-0000-0000-0000-000000000000'::uuid AND p_country IN ('IN','NG')) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-signature-scope:'||p_tenant::text||':'||p_country,0))
        OR (SELECT count(*) FROM pg_trigger WHERE tgenabled='A'
              AND tgfoid='media.protect_bound_delivery_signature_restore_history()'::regprocedure)<>4 THEN RETURN false; END IF;
    IF current_setting('transaction_isolation')<>'read committed' THEN
        IF current_setting('transaction_read_only')='on' THEN RETURN false; END IF;
        PERFORM 1 FROM media.bound_delivery_signature_restore_fences f
            WHERE f.tenant_id=p_tenant AND f.country=p_country FOR SHARE NOWAIT;
    END IF;
    RETURN NOT EXISTS (
        SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.released_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
              WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                AND newer.run_order>r.run_order));
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_scope_available(uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_signature_restore_scope_available(uuid,text)
    TO planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_erasure_runtime;


-- Enumerate only the scopes that need a separately protected startup pin.
-- Disabling new work does not hide prior provider activity or restore history.
CREATE FUNCTION media.bound_delivery_signature_restore_required_scopes()
RETURNS TABLE(tenant_id uuid,country text,namespace_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT original.tenant_id,original.country,n.namespace_id
    FROM media.bound_delivery_signature_erasure_namespaces n
    JOIN media.delivery_signature_storage_namespaces original ON original.id=n.namespace_id
    WHERE n.enabled
    UNION
    SELECT r.tenant_id,r.country,r.namespace_id FROM media.bound_delivery_signature_erasure_requests r
    UNION
    SELECT s.tenant_id,s.country,s.namespace_id FROM media.bound_delivery_signature_restore_sessions s;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_required_scopes() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_signature_restore_required_scopes() TO planext4u_media_runtime;

-- Absence of a durable receipt is never an acceptance signal after a restore.
CREATE FUNCTION media.bound_delivery_signature_restore_checkpoint_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_generation bigint,p_checkpoint text,p_inventory text,p_restore_id uuid
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_signature_restore_scope_available(p_tenant,p_country)
        AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
            WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor
              AND r.journal_id=p_journal AND r.journal_descriptor_sha256=p_journal_descriptor AND r.generation=p_generation
              AND r.checkpoint_sha256=p_checkpoint AND r.inventory_sha256=p_inventory AND r.restore_id=p_restore_id AND r.released_at IS NOT NULL
              AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
                  WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                    AND newer.run_order>r.run_order));
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_signature_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid)
    TO planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_erasure_runtime;

CREATE FUNCTION media.bound_delivery_signature_restore_mapping_matches(p_session media.bound_delivery_signature_restore_sessions)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT media.delivery_signature_original_namespace_ready(p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.descriptor_sha256)
      AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_namespaces n
          WHERE n.namespace_id=p_session.namespace_id AND n.journal_namespace_id=p_session.journal_id
            AND n.journal_descriptor_sha256=p_session.journal_descriptor_sha256);
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_mapping_matches(media.bound_delivery_signature_restore_sessions) FROM PUBLIC;

-- Only the independently authenticated restore authority supplies this
-- projection. SQL matches its facts against local owner data; it does not
-- authenticate the remote journal or infer that a provider probe occurred.
CREATE FUNCTION media.begin_bound_delivery_signature_restore(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_generation bigint,p_checkpoint text,p_inventory text,p_manifest jsonb,p_restore_id uuid
) RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    existing media.bound_delivery_signature_restore_sessions%ROWTYPE;
    manifest_sha text;
    keys constant text[] := ARRAY['asset_id','owner_id','task_id','original_change_id','retained_revision','tombstone_revision',
        'provider_version_id','provider_checksum_sha256','upload_expires_at','last_retained_at','anchor_sha256','approval_change_id',
        'policy_revision','evidence_id','catalog_sha256','authorized_at','cutoff_at','pending_sha256','verified_sha256'];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_journal,p_restore_id])
            AND p_country IN ('IN','NG') AND p_generation>0 AND jsonb_typeof(p_manifest)='array'
            AND p_descriptor ~ '^[0-9a-f]{64}$' AND p_journal_descriptor ~ '^[0-9a-f]{64}$'
            AND p_checkpoint ~ '^[0-9a-f]{64}$' AND p_inventory ~ '^[0-9a-f]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    IF repeat('0',64)=ANY(ARRAY[p_descriptor,p_journal_descriptor,p_checkpoint,p_inventory])
        OR jsonb_array_length(p_manifest)>5461 OR pg_column_size(p_manifest)>16777216
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-signature-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    manifest_sha:=encode(sha256(convert_to(p_manifest::text,'UTF8')),'hex');
    SELECT r.* INTO existing FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace ORDER BY r.run_order DESC LIMIT 1;
    IF FOUND THEN
        IF (existing.descriptor_sha256,existing.journal_id,existing.journal_descriptor_sha256)
            IS DISTINCT FROM (p_descriptor,p_journal,p_journal_descriptor) OR existing.generation>p_generation THEN RETURN 'BLOCKED'; END IF;
        IF existing.generation=p_generation AND (existing.checkpoint_sha256,existing.inventory_sha256,existing.manifest_sha256)
            IS DISTINCT FROM (p_checkpoint,p_inventory,manifest_sha) THEN RETURN 'BLOCKED'; END IF;
        IF existing.restore_id=p_restore_id THEN
            IF existing.generation<>p_generation THEN RETURN 'BLOCKED'; END IF;
            RETURN CASE WHEN existing.released_at IS NULL THEN 'QUARANTINED' ELSE 'RELEASED' END;
        END IF;
        IF EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions r
            WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=(p_tenant,p_country,p_namespace,p_restore_id))
            THEN RETURN 'BLOCKED'; END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM jsonb_array_elements(p_manifest) v(item)
        WHERE (jsonb_typeof(item)='object' AND item ?& keys AND item-keys='{}'::jsonb
            AND item->'retained_revision'='3'::jsonb AND item->'tombstone_revision'='4'::jsonb
            AND jsonb_typeof(item->'policy_revision')='number'
            AND item->>'asset_id'=(item->>'asset_id')::uuid::text
            AND item->>'owner_id'=(item->>'owner_id')::uuid::text
            AND item->>'task_id'=(item->>'task_id')::uuid::text
            AND item->>'evidence_id'=(item->>'evidence_id')::uuid::text
            AND '00000000-0000-0000-0000-000000000000'<>ALL(ARRAY[item->>'asset_id',item->>'owner_id',item->>'task_id',item->>'evidence_id'])
            AND repeat('0',64)<>ALL(ARRAY[item->>'provider_checksum_sha256',item->>'anchor_sha256',
                item->>'catalog_sha256',item->>'pending_sha256',COALESCE(item->>'verified_sha256',repeat('f',64))])) IS NOT TRUE)
        THEN RETURN 'BLOCKED'; END IF;
    INSERT INTO media.bound_delivery_signature_restore_sessions(tenant_id,country,namespace_id,descriptor_sha256,journal_id,
        journal_descriptor_sha256,generation,restore_id,checkpoint_sha256,inventory_sha256,manifest_sha256,asset_count,started_at)
    VALUES(p_tenant,p_country,p_namespace,p_descriptor,p_journal,p_journal_descriptor,p_generation,p_restore_id,
        p_checkpoint,p_inventory,manifest_sha,jsonb_array_length(p_manifest),clock_timestamp());
    INSERT INTO media.bound_delivery_signature_restore_items(tenant_id,country,namespace_id,restore_id,asset_id,owner_id,task_id,
        original_change_id,provider_version_id,provider_checksum_sha256,upload_expires_at,last_retained_at,anchor_sha256,
        approval_change_id,policy_revision,evidence_id,catalog_sha256,authorized_at,cutoff_at,pending_sha256,verified_sha256)
    SELECT p_tenant,p_country,p_namespace,p_restore_id,m.asset_id,m.owner_id,m.task_id,m.original_change_id,m.provider_version_id,
        m.provider_checksum_sha256,m.upload_expires_at,m.last_retained_at,m.anchor_sha256,m.approval_change_id,m.policy_revision,
        m.evidence_id,m.catalog_sha256,m.authorized_at,m.cutoff_at,m.pending_sha256,m.verified_sha256
    FROM jsonb_to_recordset(p_manifest) AS m(asset_id uuid,owner_id uuid,task_id uuid,original_change_id text,
        provider_version_id text,provider_checksum_sha256 text,upload_expires_at timestamptz,last_retained_at timestamptz,anchor_sha256 text,
        approval_change_id text,policy_revision bigint,evidence_id uuid,catalog_sha256 text,authorized_at timestamptz,cutoff_at timestamptz,
        pending_sha256 text,verified_sha256 text);
    -- A newer authenticated inventory must not omit an old asset or contradict its immutable anchor.
    IF existing.restore_id IS NOT NULL AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items old
        WHERE (old.tenant_id,old.country,old.namespace_id,old.restore_id)=(p_tenant,p_country,p_namespace,existing.restore_id)
        AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items current
            WHERE (current.tenant_id,current.country,current.namespace_id,current.restore_id,current.asset_id)
                =(p_tenant,p_country,p_namespace,p_restore_id,old.asset_id)
              AND (current.anchor_sha256,current.owner_id,current.task_id,current.original_change_id,
                  current.provider_version_id,current.provider_checksum_sha256,current.upload_expires_at,current.last_retained_at)
                =(old.anchor_sha256,old.owner_id,old.task_id,old.original_change_id,
                  old.provider_version_id,old.provider_checksum_sha256,old.upload_expires_at,old.last_retained_at)
              AND current.policy_revision>=old.policy_revision
              AND (current.policy_revision>old.policy_revision OR
                  (current.pending_sha256=old.pending_sha256 AND (old.verified_sha256 IS NULL OR current.verified_sha256=old.verified_sha256)))))
        THEN RAISE SQLSTATE 'P4M01'; END IF;
    INSERT INTO media.bound_delivery_signature_restore_fences(tenant_id,country,revision) VALUES(p_tenant,p_country,1)
        ON CONFLICT (tenant_id,country) DO UPDATE SET revision=bound_delivery_signature_restore_fences.revision+1;
    RETURN 'QUARANTINED';
EXCEPTION WHEN data_exception OR integrity_constraint_violation OR lock_not_available OR serialization_failure OR SQLSTATE 'P4M01'
    THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.begin_bound_delivery_signature_restore(uuid,text,uuid,text,uuid,text,bigint,text,text,jsonb,uuid) FROM PUBLIC;

CREATE FUNCTION media.bound_delivery_signature_restore_tombstone_allowed(p_old media.assets,p_new media.assets)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT p_old.purpose='DELIVERY_SIGNATURE' AND p_old.status='READY' AND p_old.lifecycle_state='READY' AND p_old.version=3
      AND p_new.status='DELETED' AND p_new.lifecycle_state='DELETED' AND p_new.version=4
      AND (to_jsonb(p_new)-ARRAY['status','lifecycle_state','version','updated_at'])=
          (to_jsonb(p_old)-ARRAY['status','lifecycle_state','version','updated_at'])
      AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items i
          JOIN media.bound_delivery_signature_restore_sessions r USING (tenant_id,country,namespace_id,restore_id)
          JOIN media.delivery_signature_original_uploads b ON b.asset_id=i.asset_id
          WHERE i.asset_id=p_old.id AND i.tenant_id=p_old.tenant_id AND i.country=p_old.country AND i.owner_id::text=p_old.owner_id
            AND i.task_id::text=p_old.resource_id AND i.namespace_id=b.namespace_id AND i.tombstoned_at=p_new.updated_at
            AND i.provider_version_id=b.provider_version_id AND i.provider_checksum_sha256=b.provider_checksum_sha256
            AND i.provider_checksum_sha256=p_old.checksum_sha256 AND i.upload_expires_at=b.grant_expires_at
            AND i.upload_expires_at=p_old.upload_expires_at AND b.sealed_at=p_old.ready_at AND r.released_at IS NULL
            AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_sessions newer
                WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                  AND newer.run_order>r.run_order));
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_signature_restore_tombstone_allowed(media.assets,media.assets) FROM PUBLIC;

CREATE FUNCTION media.reapply_bound_delivery_signature_restore_asset(
    p_tenant uuid,p_country text,p_namespace uuid,p_checkpoint text,p_restore_id uuid,p_asset uuid,
    p_current_provider_sha256 text,p_provider_observed_at timestamptz
) RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    session media.bound_delivery_signature_restore_sessions%ROWTYPE;
    item media.bound_delivery_signature_restore_items%ROWTYPE;
    source_asset media.assets%ROWTYPE;
    origin media.delivery_signature_original_uploads%ROWTYPE;
    upload media.upload_sessions%ROWTYPE;
    locked record;
    closed_at timestamptz;
    observed timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_restore_id,p_asset])
            AND p_country IN ('IN','NG') AND p_checkpoint ~ '^[0-9a-f]{64}$') IS NOT TRUE
        OR (p_current_provider_sha256 IS NULL)<>(p_provider_observed_at IS NULL)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-signature-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    SELECT r.* INTO session FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR session.checkpoint_sha256<>p_checkpoint OR session.restore_id<>p_restore_id THEN RETURN 'BLOCKED'; END IF;
    SELECT i.* INTO item FROM media.bound_delivery_signature_restore_items i
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)
          =(p_tenant,p_country,p_namespace,p_restore_id,p_asset) FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    IF p_current_provider_sha256 IS NOT NULL AND (item.verified_sha256 IS NULL
        OR (p_current_provider_sha256 ~ '^[0-9a-f]{64}$' AND p_current_provider_sha256<>repeat('0',64)
            AND isfinite(p_provider_observed_at) AND p_provider_observed_at>=session.started_at
            AND p_provider_observed_at<=clock_timestamp()) IS NOT TRUE
        OR (item.current_provider_sha256 IS NOT NULL AND
            item.current_provider_sha256<>p_current_provider_sha256)) THEN RETURN 'BLOCKED'; END IF;
    IF NOT media.bound_delivery_signature_restore_mapping_matches(session) THEN RETURN 'QUARANTINED'; END IF;
    IF session.released_at IS NOT NULL THEN
        RETURN CASE WHEN item.tombstoned_at IS NOT NULL AND item.current_provider_sha256 IS NOT NULL THEN 'RECONCILED' ELSE 'BLOCKED' END;
    END IF;
    closed_at:=media.lock_delivery_signature_reference_proof(p_asset,p_tenant,p_country,item.owner_id,item.task_id);
    IF closed_at IS NULL THEN RETURN 'QUARANTINED'; END IF;
    SELECT * INTO locked FROM media.lock_delivery_signature_original_upload_for_restore(p_tenant,p_country,item.owner_id,item.task_id,
        p_asset,p_namespace,session.descriptor_sha256);
    IF NOT FOUND THEN RETURN 'QUARANTINED'; END IF;
    source_asset:=locked.asset; origin:=locked.origin; upload:=locked.upload;
    IF (origin.closed_at IS NULL AND origin.sealed_at IS NOT NULL AND origin.provider_version_id=item.provider_version_id
        AND origin.provider_checksum_sha256=item.provider_checksum_sha256 AND origin.grant_checksum_sha256=item.provider_checksum_sha256
        AND origin.original_key='tenants/'||p_tenant::text||'/owners/'||item.owner_id::text||'/media/'||p_asset::text
        AND source_asset.ready_at=origin.sealed_at AND source_asset.rejected_code IS NULL AND upload.completed_at=origin.sealed_at
        AND origin.grant_expires_at=item.upload_expires_at AND isfinite(source_asset.updated_at)
        AND source_asset.updated_at>=origin.sealed_at AND closed_at<=item.last_retained_at
        AND item.authorized_at<=session.started_at) IS NOT TRUE THEN RETURN 'QUARANTINED'; END IF;
    IF (source_asset.status,source_asset.lifecycle_state,source_asset.version)=('READY','READY',3) THEN
        IF item.tombstoned_at IS NOT NULL OR
            greatest(closed_at,source_asset.updated_at,origin.grant_expires_at)<>item.last_retained_at
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_jobs j WHERE j.asset_id=p_asset)
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items earlier
                WHERE earlier.asset_id=p_asset AND earlier.tombstoned_at IS NOT NULL) THEN RETURN 'QUARANTINED'; END IF;
        observed:=clock_timestamp();
        UPDATE media.bound_delivery_signature_restore_items i SET tombstoned_at=observed
            WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=(p_tenant,p_country,p_namespace,p_restore_id,p_asset);
        UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=observed WHERE a.id=p_asset;
    ELSIF (source_asset.status,source_asset.lifecycle_state,source_asset.version)=('DELETED','DELETED',4) THEN
        IF NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_jobs j
            JOIN media.bound_delivery_signature_erasure_requests r ON r.change_id=j.request_id
            WHERE j.asset_id=p_asset AND j.request_id=item.original_change_id AND j.task_id=item.task_id
              AND j.provider_version_id=item.provider_version_id AND j.provider_checksum_sha256=item.provider_checksum_sha256
              AND j.original_key=origin.original_key AND j.content_type=source_asset.content_type AND j.size_bytes=source_asset.size_bytes
              AND j.grant_created_at=origin.grant_created_at AND j.grant_expires_at=origin.grant_expires_at
              AND j.sealed_at=origin.sealed_at AND j.last_retained_at=item.last_retained_at AND r.queued_at=source_asset.updated_at
              AND greatest(closed_at,j.source_updated_at,origin.grant_expires_at)=item.last_retained_at
              AND (r.tenant_id,r.country,r.namespace_id,r.rider_id)=(p_tenant,p_country,p_namespace,item.owner_id)
              AND (r.descriptor_sha256,r.journal_namespace_id,r.journal_descriptor_sha256)=
                  (session.descriptor_sha256,session.journal_id,session.journal_descriptor_sha256))
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items earlier
              WHERE earlier.asset_id=p_asset AND earlier.tenant_id=p_tenant AND earlier.country=p_country AND earlier.namespace_id=p_namespace
                AND earlier.anchor_sha256=item.anchor_sha256 AND earlier.tombstoned_at=source_asset.updated_at
                AND earlier.owner_id=item.owner_id AND earlier.task_id=item.task_id AND earlier.original_change_id=item.original_change_id
                AND earlier.provider_version_id=item.provider_version_id AND earlier.provider_checksum_sha256=item.provider_checksum_sha256
                AND earlier.upload_expires_at=item.upload_expires_at AND earlier.last_retained_at=item.last_retained_at) THEN RETURN 'QUARANTINED'; END IF;
        observed:=source_asset.updated_at;
        UPDATE media.bound_delivery_signature_restore_items i SET tombstoned_at=observed
            WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=(p_tenant,p_country,p_namespace,p_restore_id,p_asset)
              AND i.tombstoned_at IS NULL;
    ELSE RETURN 'QUARANTINED'; END IF;
    IF p_current_provider_sha256 IS NOT NULL AND item.current_provider_sha256 IS NULL THEN
        UPDATE media.bound_delivery_signature_restore_items i SET current_provider_sha256=p_current_provider_sha256,
            provider_observed_at=p_provider_observed_at
            WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id,i.asset_id)=(p_tenant,p_country,p_namespace,p_restore_id,p_asset);
    END IF;
    RETURN CASE WHEN COALESCE(item.current_provider_sha256,p_current_provider_sha256) IS NULL THEN 'TOMBSTONED' ELSE 'RECONCILED' END;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'QUARANTINED';
END $$;
REVOKE ALL ON FUNCTION media.reapply_bound_delivery_signature_restore_asset(uuid,text,uuid,text,uuid,uuid,text,timestamptz) FROM PUBLIC;

CREATE FUNCTION media.finish_bound_delivery_signature_restore(p_tenant uuid,p_country text,p_namespace uuid,p_checkpoint text,p_restore_id uuid)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE session media.bound_delivery_signature_restore_sessions%ROWTYPE;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_restore_id])
            AND p_country IN ('IN','NG') AND p_checkpoint ~ '^[0-9a-f]{64}$') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-signature-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    SELECT r.* INTO session FROM media.bound_delivery_signature_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR session.checkpoint_sha256<>p_checkpoint OR session.restore_id<>p_restore_id THEN RETURN 'BLOCKED'; END IF;
    IF NOT media.bound_delivery_signature_restore_mapping_matches(session) THEN RETURN 'QUARANTINED'; END IF;
    IF session.released_at IS NOT NULL THEN RETURN 'RELEASED'; END IF;
    IF (SELECT count(*) FROM media.bound_delivery_signature_restore_items i
        JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
          AND a.resource_id=i.task_id::text AND a.status='DELETED' AND a.lifecycle_state='DELETED' AND a.version=4
          AND a.updated_at=i.tombstoned_at
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id)=(p_tenant,p_country,p_namespace,p_restore_id)
          AND i.verified_sha256 IS NOT NULL AND i.current_provider_sha256 IS NOT NULL
          AND i.provider_observed_at>=session.started_at)<>session.asset_count THEN RETURN 'QUARANTINED'; END IF;
    UPDATE media.bound_delivery_signature_restore_sessions r SET released_at=clock_timestamp()
        WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=(p_tenant,p_country,p_namespace,p_restore_id);
    UPDATE media.bound_delivery_signature_restore_fences f SET revision=f.revision+1
        WHERE f.tenant_id=p_tenant AND f.country=p_country;
    RETURN 'RELEASED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'QUARANTINED';
END $$;
REVOKE ALL ON FUNCTION media.finish_bound_delivery_signature_restore(uuid,text,uuid,text,uuid) FROM PUBLIC;


CREATE FUNCTION media.lock_delivery_signature_original_upload_for_restore(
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
REVOKE ALL ON FUNCTION media.lock_delivery_signature_original_upload_for_restore(uuid,text,uuid,uuid,uuid,uuid,text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION media.lock_delivery_signature_original_upload(
    p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid,p_namespace uuid,p_descriptor_sha256 text
) RETURNS TABLE(asset media.assets,origin media.delivery_signature_original_uploads,upload media.upload_sessions)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF NOT media.bound_delivery_signature_restore_scope_available(p_tenant,p_country) THEN RETURN; END IF;
    RETURN QUERY SELECT * FROM media.lock_delivery_signature_original_upload_for_restore(
        p_tenant,p_country,p_rider,p_task,p_asset,p_namespace,p_descriptor_sha256);
END $$;

CREATE OR REPLACE FUNCTION media.read_delivery_signature_original_storage(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_asset uuid)
RETURNS TABLE(namespace_id uuid,descriptor_sha256 text,original_key text,grant_created_at timestamptz,grant_expires_at timestamptz,
    provider_version_id text,provider_checksum_sha256 text,sealed_at timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE asset media.assets%ROWTYPE;
BEGIN
    IF NOT media.bound_delivery_signature_restore_scope_available(p_tenant,p_country) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature scope is quarantined';
    END IF;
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

CREATE OR REPLACE FUNCTION media.fence_delivery_signature_namespace_scope()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE scope_key bigint;
BEGIN
    -- Do not allow a writer with a stale snapshot to miss provisioning.
    IF current_setting('transaction_isolation')<>'read committed' THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage scope must be current';
    END IF;
    scope_key:=hashtextextended('media-delivery-signature-scope:'||NEW.tenant_id::text||':'||NEW.country::text,0);
    IF TG_TABLE_NAME='delivery_signature_storage_namespaces' THEN
        IF pg_try_advisory_xact_lock(scope_key) THEN
            INSERT INTO media.bound_delivery_signature_restore_fences(tenant_id,country) VALUES(NEW.tenant_id,NEW.country)
                ON CONFLICT DO NOTHING;
            RETURN NEW;
        END IF;
    ELSIF media.bound_delivery_signature_restore_scope_available(NEW.tenant_id,NEW.country::text) THEN RETURN NEW;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage scope is busy';
END $$;

CREATE OR REPLACE FUNCTION media.private_delivery_evidence_reference_allowed(
    p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_purpose text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF (p_country IN ('IN','NG') AND p_purpose IN ('DELIVERY_SIGNATURE','DELIVERY_PHOTO') AND
        '00000000-0000-0000-0000-000000000000'::uuid <> ALL(ARRAY[p_asset,p_tenant,p_rider,p_task])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
        OR (p_purpose='DELIVERY_SIGNATURE' AND NOT media.bound_delivery_signature_restore_scope_available(p_tenant,p_country))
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

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND (media.bound_delivery_signature_tombstone_allowed(OLD,NEW) IS TRUE
        OR media.bound_delivery_signature_restore_tombstone_allowed(OLD,NEW) IS TRUE) THEN RETURN NEW; END IF;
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

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND (media.bound_delivery_signature_tombstone_allowed(OLD,NEW) IS TRUE
        OR media.bound_delivery_signature_restore_tombstone_allowed(OLD,NEW) IS TRUE) THEN RETURN NEW; END IF;
    IF OLD.purpose='DELIVERY_SIGNATURE' THEN
        SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b WHERE b.asset_id=OLD.id;
        IF FOUND THEN
            IF NOT media.bound_delivery_signature_restore_scope_available(origin.tenant_id,origin.country) THEN
                RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature scope is quarantined';
            END IF;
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

CREATE OR REPLACE FUNCTION media.bound_delivery_signature_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_signature_restore_scope_available(p_tenant,p_country)
        AND media.delivery_signature_original_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256)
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

CREATE OR REPLACE FUNCTION media.bound_delivery_signature_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor_sha256 text,
    p_journal_namespace uuid,p_journal_descriptor_sha256 text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_signature_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor_sha256)
        AND EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_namespaces n WHERE n.namespace_id=p_namespace AND n.enabled
            AND n.journal_namespace_id=p_journal_namespace AND n.journal_descriptor_sha256=p_journal_descriptor_sha256);
$$;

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
              WHERE j.request_id=r.change_id AND j.completed_at IS NULL
                AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id))
        LIMIT 2) INTO pending;
    IF cardinality(pending)>1 THEN RETURN 'BLOCKED'; END IF;
    IF cardinality(pending)=1 THEN
        IF NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_requests r WHERE r.change_id=pending[1]
                AND r.descriptor_sha256=p_descriptor_sha256 AND r.journal_namespace_id=namespace.journal_namespace_id
                AND r.journal_descriptor_sha256=namespace.journal_descriptor_sha256)
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_approvals a
                WHERE a.request_id=pending[1] AND a.policy_revision>=p_revision)
            OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_jobs j
                WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND j.last_retained_at>cutoff_at
                  AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id))
            THEN RETURN 'BLOCKED'; END IF;
        INSERT INTO media.bound_delivery_signature_erasure_approvals VALUES(p_change,pending[1],p_revision,p_evidence,p_catalog);
        UPDATE media.bound_delivery_signature_erasure_jobs j SET last_status='QUEUED',next_attempt_at=greatest(observed,j.grant_expires_at)
            WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND (j.lease_until IS NULL OR j.lease_until<=observed)
              AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id);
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
        WHEN bool_or(j.completed_at IS NULL AND EXISTS (SELECT 1
            FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id)) THEN 'BLOCKED'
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
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id)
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
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.lease_drain_seconds=p_drain_seconds AND j.completed_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_signature_restore_items restored WHERE restored.asset_id=j.asset_id);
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

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_signature_child()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid;
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b WHERE b.asset_id=target;
    IF FOUND THEN
        IF NOT media.bound_delivery_signature_restore_scope_available(origin.tenant_id,origin.country) THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature scope is quarantined';
        END IF;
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

RESET ROLE;
