SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

-- One versioned sentinel per provisioned tenant/country lets a SERIALIZABLE
-- Fulfillment writer reject a pre-quarantine snapshot without changing assets.
CREATE TABLE media.bound_delivery_photo_restore_fences (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country='IN'),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision>=0),
    PRIMARY KEY (tenant_id,country)
);
INSERT INTO media.bound_delivery_photo_restore_fences(tenant_id,country)
    SELECT DISTINCT tenant_id,country FROM media.delivery_photo_storage_namespaces
    UNION SELECT DISTINCT tenant_id,country FROM media.assets WHERE purpose='DELIVERY_PHOTO' AND country='IN';

CREATE TABLE media.bound_delivery_photo_restore_sessions (
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country='IN'),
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
CREATE TABLE media.bound_delivery_photo_restore_items (
    tenant_id uuid NOT NULL,
    country text NOT NULL,
    namespace_id uuid NOT NULL,
    restore_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    owner_id uuid NOT NULL,
    task_id uuid NOT NULL,
    order_id uuid NOT NULL,customer_id uuid NOT NULL,used_photo_id uuid NOT NULL CHECK(used_photo_id<>asset_id),
    derived_version_id text NOT NULL CHECK(octet_length(derived_version_id) BETWEEN 1 AND 1024 AND derived_version_id<>'null' AND derived_version_id ~ '^[A-Za-z0-9+._=/-]+$'),
    derived_sha256 text NOT NULL CHECK(derived_sha256 ~ '^[a-f0-9]{64}$' AND derived_sha256<>repeat('0',64)),
    processing_version text NOT NULL CHECK(processing_version='private-v1'),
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
        REFERENCES media.bound_delivery_photo_restore_sessions(tenant_id,country,namespace_id,restore_id)
);
CREATE INDEX bound_photo_restore_scope_order_idx
    ON media.bound_delivery_photo_restore_sessions(tenant_id,country,namespace_id,run_order DESC);
CREATE INDEX bound_photo_restore_asset_idx ON media.bound_delivery_photo_restore_items(asset_id);
REVOKE ALL ON media.bound_delivery_photo_restore_fences,media.bound_delivery_photo_restore_sessions,media.bound_delivery_photo_restore_items
    FROM PUBLIC,planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;

CREATE FUNCTION media.protect_bound_delivery_photo_restore_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' THEN
        IF TG_TABLE_NAME='bound_delivery_photo_restore_sessions' THEN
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
    RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery photo restore history is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_delivery_photo_restore_history() FROM PUBLIC;
DO $$
DECLARE rel text;
BEGIN
    FOREACH rel IN ARRAY ARRAY['bound_delivery_photo_restore_sessions','bound_delivery_photo_restore_items'] LOOP
        EXECUTE format('CREATE TRIGGER bound_photo_restore_immutable BEFORE UPDATE OR DELETE ON media.%I
            FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_photo_restore_history()',rel);
        EXECUTE format('CREATE TRIGGER bound_photo_restore_no_truncate BEFORE TRUNCATE ON media.%I
            FOR EACH STATEMENT EXECUTE FUNCTION media.protect_bound_delivery_photo_restore_history()',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_photo_restore_immutable',rel);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_photo_restore_no_truncate',rel);
    END LOOP;
END $$;

CREATE FUNCTION media.bound_delivery_photo_restore_scope_available(p_tenant uuid,p_country text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF (p_tenant<>'00000000-0000-0000-0000-000000000000'::uuid AND p_country='IN') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-scope:'||p_tenant::text||':'||p_country,0))
        OR NOT media.bound_delivery_photo_restore_guards_ready() THEN RETURN false; END IF;
    IF current_setting('transaction_isolation')<>'read committed' THEN
        IF current_setting('transaction_read_only')='on' THEN RETURN false; END IF;
        PERFORM 1 FROM media.bound_delivery_photo_restore_fences f
            WHERE f.tenant_id=p_tenant AND f.country=p_country FOR SHARE NOWAIT;
        IF NOT FOUND THEN RETURN false;END IF;
    END IF;
    RETURN NOT EXISTS (
        SELECT 1 FROM media.bound_delivery_photo_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.released_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_sessions newer
              WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                AND newer.run_order>r.run_order));
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_scope_available(uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_restore_scope_available(uuid,text)
    TO planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;


-- Enumerate only the scopes that need a separately protected startup pin.
-- Disabling new work does not hide prior provider activity or restore history.
CREATE FUNCTION media.bound_delivery_photo_restore_required_scopes()
RETURNS TABLE(tenant_id uuid,country text,namespace_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT original.tenant_id,original.country,n.namespace_id
    FROM media.bound_delivery_photo_erasure_namespaces n
    JOIN media.delivery_photo_storage_namespaces original ON original.id=n.namespace_id
    WHERE n.enabled
    UNION
    SELECT r.tenant_id,r.country,r.namespace_id FROM media.bound_delivery_photo_erasure_requests r
    UNION
    SELECT s.tenant_id,s.country,s.namespace_id FROM media.bound_delivery_photo_restore_sessions s;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_required_scopes() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_restore_required_scopes() TO planext4u_media_runtime;

-- Absence of a durable receipt is never an acceptance signal after a restore.
CREATE FUNCTION media.bound_delivery_photo_restore_checkpoint_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_generation bigint,p_checkpoint text,p_inventory text,p_restore_id uuid
) RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_photo_restore_scope_available(p_tenant,p_country)
        AND EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_sessions r
            WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor
              AND r.journal_id=p_journal AND r.journal_descriptor_sha256=p_journal_descriptor AND r.generation=p_generation
              AND r.checkpoint_sha256=p_checkpoint AND r.inventory_sha256=p_inventory AND r.restore_id=p_restore_id AND r.released_at IS NOT NULL
              AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_sessions newer
                  WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id
                    AND newer.run_order>r.run_order));
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid)
    TO planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;

CREATE FUNCTION media.bound_delivery_photo_restore_mapping_matches(p_session media.bound_delivery_photo_restore_sessions)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT media.delivery_photo_storage_namespace_ready(p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.descriptor_sha256)
      AND EXISTS (SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces n
          WHERE n.namespace_id=p_session.namespace_id AND n.journal_namespace_id=p_session.journal_id
            AND n.journal_descriptor_sha256=p_session.journal_descriptor_sha256);
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_mapping_matches(media.bound_delivery_photo_restore_sessions) FROM PUBLIC;

-- Only the independently authenticated restore authority supplies this
-- projection. SQL matches its facts against local owner data; it does not
-- authenticate the remote journal or infer that a provider probe occurred.
CREATE FUNCTION media.begin_bound_delivery_photo_restore(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text,
    p_generation bigint,p_checkpoint text,p_inventory text,p_manifest jsonb,p_restore_id uuid
) RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    existing media.bound_delivery_photo_restore_sessions%ROWTYPE;
    manifest_sha text;
    keys constant text[] := ARRAY['asset_id','owner_id','task_id','original_change_id','retained_revision','tombstone_revision',
        'order_id','customer_id','used_photo_id','derived_version_id','derived_sha256','processing_version',
        'provider_version_id','provider_checksum_sha256','upload_expires_at','last_retained_at','anchor_sha256','approval_change_id',
        'policy_revision','evidence_id','catalog_sha256','authorized_at','cutoff_at','pending_sha256','verified_sha256'];
BEGIN
    IF NOT media.bound_delivery_photo_restore_guards_ready() OR current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_journal,p_restore_id])
            AND p_country='IN' AND p_generation>0 AND jsonb_typeof(p_manifest)='array'
            AND p_descriptor ~ '^[0-9a-f]{64}$' AND p_journal_descriptor ~ '^[0-9a-f]{64}$'
            AND p_checkpoint ~ '^[0-9a-f]{64}$' AND p_inventory ~ '^[0-9a-f]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    IF repeat('0',64)=ANY(ARRAY[p_descriptor,p_journal_descriptor,p_checkpoint,p_inventory])
        OR jsonb_array_length(p_manifest)>5461 OR pg_column_size(p_manifest)>16777216
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    manifest_sha:=encode(sha256(convert_to(p_manifest::text,'UTF8')),'hex');
    SELECT r.* INTO existing FROM media.bound_delivery_photo_restore_sessions r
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
        IF EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_sessions r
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
            AND item->>'order_id'=(item->>'order_id')::uuid::text AND item->>'customer_id'=(item->>'customer_id')::uuid::text AND item->>'used_photo_id'=(item->>'used_photo_id')::uuid::text
            AND item->>'used_photo_id'<>item->>'asset_id' AND item->>'processing_version'='private-v1'
            AND '00000000-0000-0000-0000-000000000000'<>ALL(ARRAY[item->>'asset_id',item->>'owner_id',item->>'task_id',item->>'evidence_id',item->>'order_id',item->>'customer_id',item->>'used_photo_id'])
            AND repeat('0',64)<>ALL(ARRAY[item->>'provider_checksum_sha256',item->>'derived_sha256',item->>'anchor_sha256',
                item->>'catalog_sha256',item->>'pending_sha256',COALESCE(item->>'verified_sha256',repeat('f',64))])) IS NOT TRUE)
        THEN RETURN 'BLOCKED'; END IF;
    INSERT INTO media.bound_delivery_photo_restore_sessions(tenant_id,country,namespace_id,descriptor_sha256,journal_id,
        journal_descriptor_sha256,generation,restore_id,checkpoint_sha256,inventory_sha256,manifest_sha256,asset_count,started_at)
    VALUES(p_tenant,p_country,p_namespace,p_descriptor,p_journal,p_journal_descriptor,p_generation,p_restore_id,
        p_checkpoint,p_inventory,manifest_sha,jsonb_array_length(p_manifest),clock_timestamp());
    INSERT INTO media.bound_delivery_photo_restore_items(tenant_id,country,namespace_id,restore_id,asset_id,owner_id,task_id,
        order_id,customer_id,used_photo_id,derived_version_id,derived_sha256,processing_version,
        original_change_id,provider_version_id,provider_checksum_sha256,upload_expires_at,last_retained_at,anchor_sha256,
        approval_change_id,policy_revision,evidence_id,catalog_sha256,authorized_at,cutoff_at,pending_sha256,verified_sha256)
    SELECT p_tenant,p_country,p_namespace,p_restore_id,m.asset_id,m.owner_id,m.task_id,m.order_id,m.customer_id,m.used_photo_id,m.derived_version_id,m.derived_sha256,m.processing_version,m.original_change_id,m.provider_version_id,
        m.provider_checksum_sha256,m.upload_expires_at,m.last_retained_at,m.anchor_sha256,m.approval_change_id,m.policy_revision,
        m.evidence_id,m.catalog_sha256,m.authorized_at,m.cutoff_at,m.pending_sha256,m.verified_sha256
    FROM jsonb_to_recordset(p_manifest) AS m(asset_id uuid,owner_id uuid,task_id uuid,order_id uuid,customer_id uuid,used_photo_id uuid,derived_version_id text,derived_sha256 text,processing_version text,original_change_id text,
        provider_version_id text,provider_checksum_sha256 text,upload_expires_at timestamptz,last_retained_at timestamptz,anchor_sha256 text,
        approval_change_id text,policy_revision bigint,evidence_id uuid,catalog_sha256 text,authorized_at timestamptz,cutoff_at timestamptz,
        pending_sha256 text,verified_sha256 text);
    -- A newer authenticated inventory must not omit an old asset or contradict its immutable anchor.
    IF existing.restore_id IS NOT NULL AND EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_items old
        WHERE (old.tenant_id,old.country,old.namespace_id,old.restore_id)=(p_tenant,p_country,p_namespace,existing.restore_id)
        AND NOT EXISTS (SELECT 1 FROM media.bound_delivery_photo_restore_items current
            WHERE (current.tenant_id,current.country,current.namespace_id,current.restore_id,current.asset_id)
                =(p_tenant,p_country,p_namespace,p_restore_id,old.asset_id)
              AND (current.anchor_sha256,current.owner_id,current.task_id,current.order_id,current.customer_id,current.used_photo_id,current.derived_version_id,current.derived_sha256,current.processing_version,current.original_change_id,
                  current.provider_version_id,current.provider_checksum_sha256,current.upload_expires_at,current.last_retained_at)
                =(old.anchor_sha256,old.owner_id,old.task_id,old.order_id,old.customer_id,old.used_photo_id,old.derived_version_id,old.derived_sha256,old.processing_version,old.original_change_id,
                  old.provider_version_id,old.provider_checksum_sha256,old.upload_expires_at,old.last_retained_at)
              AND current.policy_revision>=old.policy_revision
              AND (current.policy_revision>old.policy_revision OR
                  (current.pending_sha256=old.pending_sha256 AND (old.verified_sha256 IS NULL OR current.verified_sha256=old.verified_sha256)))))
        THEN RAISE SQLSTATE 'P4M01'; END IF;
    INSERT INTO media.bound_delivery_photo_restore_fences(tenant_id,country,revision) VALUES(p_tenant,p_country,1)
        ON CONFLICT (tenant_id,country) DO UPDATE SET revision=bound_delivery_photo_restore_fences.revision+1;
    RETURN 'QUARANTINED';
EXCEPTION WHEN data_exception OR integrity_constraint_violation OR lock_not_available OR serialization_failure OR SQLSTATE 'P4M01'
    THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.begin_bound_delivery_photo_restore(uuid,text,uuid,text,uuid,text,bigint,text,text,jsonb,uuid) FROM PUBLIC;

-- An exact authenticated restore item permits only the old READY3 -> DELETED4
-- replay. It grants neither provider mutation nor a new physical approval.
CREATE FUNCTION media.bound_delivery_photo_restore_tombstone_allowed(p_old media.assets,p_new media.assets)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
 SELECT p_old.country='IN' AND p_old.purpose='DELIVERY_PHOTO' AND p_old.status='READY' AND p_old.lifecycle_state='READY' AND p_old.version=3
  AND p_new.status='DELETED' AND p_new.lifecycle_state='DELETED' AND p_new.version=4
  AND (to_jsonb(p_new)-ARRAY['status','lifecycle_state','version','updated_at'])=(to_jsonb(p_old)-ARRAY['status','lifecycle_state','version','updated_at'])
  AND EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items i JOIN media.bound_delivery_photo_restore_sessions r USING(tenant_id,country,namespace_id,restore_id)
   JOIN media.delivery_photo_uploads b ON b.asset_id=i.asset_id
   WHERE i.asset_id=p_old.id AND i.tenant_id=p_old.tenant_id AND i.country=p_old.country AND i.owner_id::text=p_old.owner_id AND i.task_id::text=p_old.resource_id
    AND i.namespace_id=b.namespace_id AND i.tombstoned_at=p_new.updated_at AND r.released_at IS NULL
    AND i.provider_version_id=b.original_version_id AND i.provider_checksum_sha256=b.grant_checksum_sha256
    AND i.derived_version_id=b.derived_version_id AND i.derived_sha256=b.derived_checksum_sha256 AND i.derived_sha256=p_old.checksum_sha256
    AND i.processing_version=p_old.private_processing_version AND i.upload_expires_at=b.grant_expires_at AND i.upload_expires_at=p_old.upload_expires_at
    AND b.sealed_at=p_old.ready_at AND b.sealed_at=p_old.processed_at
    AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_sessions newer WHERE newer.tenant_id=r.tenant_id AND newer.country=r.country AND newer.namespace_id=r.namespace_id AND newer.run_order>r.run_order));
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_tombstone_allowed(media.assets,media.assets) FROM PUBLIC;

CREATE FUNCTION media.reapply_bound_delivery_photo_restore_asset(p_tenant uuid,p_country text,p_namespace uuid,p_checkpoint text,p_restore uuid,p_asset uuid,p_provider_sha text,p_provider_at timestamptz)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE r media.bound_delivery_photo_restore_sessions%ROWTYPE; i media.bound_delivery_photo_restore_items%ROWTYPE;
 a media.assets%ROWTYPE;b media.delivery_photo_uploads%ROWTYPE;u media.upload_sessions%ROWTYPE;j media.processing_jobs%ROWTYPE;
 f timestamptz;o timestamptz;c timestamptz;retained timestamptz;observed timestamptz;
BEGIN
 IF NOT media.bound_delivery_photo_restore_guards_ready() OR current_setting('transaction_isolation')<>'read committed' OR (p_country='IN' AND
  '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_restore,p_asset]) AND p_checkpoint ~ '^[a-f0-9]{64}$') IS NOT TRUE
  OR (p_provider_sha IS NULL)<>(p_provider_at IS NULL)
  OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
  OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
  OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||p_tenant::text||':'||p_country,0)) THEN RETURN 'BLOCKED';END IF;
 SELECT * INTO r FROM media.bound_delivery_photo_restore_sessions s WHERE s.tenant_id=p_tenant AND s.country=p_country AND s.namespace_id=p_namespace ORDER BY s.run_order DESC LIMIT 1;
 IF NOT FOUND OR r.checkpoint_sha256<>p_checkpoint OR r.restore_id<>p_restore THEN RETURN 'BLOCKED';END IF;
 SELECT * INTO i FROM media.bound_delivery_photo_restore_items x WHERE (x.tenant_id,x.country,x.namespace_id,x.restore_id,x.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset) FOR UPDATE NOWAIT;
 IF NOT FOUND THEN RETURN 'BLOCKED';END IF;
 IF p_provider_sha IS NOT NULL AND (i.verified_sha256 IS NULL OR (p_provider_sha ~ '^[a-f0-9]{64}$' AND p_provider_sha<>repeat('0',64)
  AND isfinite(p_provider_at) AND p_provider_at>=r.started_at AND p_provider_at<=clock_timestamp()) IS NOT TRUE
  OR (i.current_provider_sha256 IS NOT NULL AND i.current_provider_sha256<>p_provider_sha)) THEN RETURN 'BLOCKED';END IF;
 IF media.bound_delivery_photo_restore_mapping_matches(r) IS NOT TRUE THEN RETURN 'QUARANTINED';END IF;
 f:=fulfillment.lock_unused_delivery_photo_source(p_tenant,p_country,i.owner_id,i.task_id,i.order_id,i.customer_id,i.used_photo_id,p_asset);
 o:=ordering.lock_unused_delivery_photo_retained_at(p_tenant,p_country,i.customer_id,i.order_id,i.used_photo_id,p_asset);
 c:=commerce.lock_unused_delivery_photo_retained_at(p_tenant,p_country,i.customer_id,i.order_id,i.used_photo_id,p_asset);
 IF f IS NULL OR o IS NULL OR c IS NULL THEN RETURN 'QUARANTINED';END IF;
 SELECT * INTO a FROM media.assets WHERE id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=i.owner_id::text AND resource_id=i.task_id::text FOR UPDATE NOWAIT;
 IF NOT FOUND OR a.purpose<>'DELIVERY_PHOTO' OR a.classification<>'CONFIDENTIAL' OR a.rejected_code IS NOT NULL OR a.private_processing_version IS DISTINCT FROM 'private-v1' OR a.visual_processing_version IS NOT NULL THEN RETURN 'QUARANTINED';END IF;
 SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=p_asset AND namespace_id=p_namespace AND tenant_id=p_tenant AND country=p_country AND rider_id=i.owner_id AND task_id=i.task_id FOR SHARE NOWAIT;
 IF NOT FOUND OR b.closed_at IS NOT NULL OR b.sealed_at IS NULL OR
  (b.original_version_id,b.grant_checksum_sha256,b.derived_version_id,b.derived_checksum_sha256,b.grant_expires_at)
   IS DISTINCT FROM (i.provider_version_id,i.provider_checksum_sha256,i.derived_version_id,i.derived_sha256,i.upload_expires_at)
  OR (a.created_at,a.upload_expires_at,a.ready_at,a.processed_at,a.processing_source_sha256,a.checksum_sha256,a.content_type,a.size_bytes,a.object_key)
   IS DISTINCT FROM (b.grant_created_at,b.grant_expires_at,b.sealed_at,b.sealed_at,b.grant_checksum_sha256,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.original_key||'/private-v1/'||b.grant_checksum_sha256)
  THEN RETURN 'QUARANTINED';END IF;
 SELECT * INTO u FROM media.upload_sessions WHERE id=p_asset AND asset_id=p_asset AND created_at=b.grant_created_at AND expires_at=b.grant_expires_at AND completed_at=b.sealed_at FOR SHARE NOWAIT;
 IF NOT FOUND OR EXISTS(SELECT 1 FROM media.upload_sessions WHERE asset_id=p_asset AND id<>p_asset) THEN RETURN 'QUARANTINED';END IF;
 SELECT * INTO j FROM media.processing_jobs WHERE asset_id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=i.owner_id::text AND attempts>0
  AND completed_at>=b.sealed_at AND isfinite(completed_at) AND lease_token IS NULL AND lease_until IS NULL FOR SHARE NOWAIT;
 IF NOT FOUND THEN RETURN 'QUARANTINED';END IF;
 retained:=greatest(f,o,c,b.grant_expires_at,b.sealed_at,j.completed_at);
 IF retained<>i.last_retained_at OR i.authorized_at>r.started_at THEN RETURN 'QUARANTINED';END IF;
 IF r.released_at IS NOT NULL THEN
  RETURN CASE WHEN a.status='DELETED' AND a.lifecycle_state='DELETED' AND a.version=4 AND a.updated_at=i.tombstoned_at AND i.current_provider_sha256 IS NOT NULL THEN 'RECONCILED' ELSE 'BLOCKED' END;
 END IF;
 IF (a.status,a.lifecycle_state,a.version)=('READY','READY',3) THEN
  IF i.tombstoned_at IS NOT NULL OR EXISTS(SELECT 1 FROM media.unused_delivery_photo_tombstones WHERE asset_id=p_asset)
   OR EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_requests WHERE asset_id=p_asset)
   OR EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items x WHERE x.asset_id=p_asset AND x.tombstoned_at IS NOT NULL) THEN RETURN 'QUARANTINED';END IF;
  observed:=clock_timestamp();
  UPDATE media.bound_delivery_photo_restore_items x SET tombstoned_at=observed WHERE (x.tenant_id,x.country,x.namespace_id,x.restore_id,x.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset);
  UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=observed WHERE id=p_asset;
 ELSIF (a.status,a.lifecycle_state,a.version)=('DELETED','DELETED',4) THEN
  IF NOT EXISTS(SELECT 1 FROM media.unused_delivery_photo_tombstones t WHERE t.asset_id=p_asset AND t.change_id=i.original_change_id
    AND (t.tenant_id,t.country,t.rider_id,t.task_id,t.order_id,t.customer_id,t.used_photo_id,t.reserved_at)=(p_tenant,p_country,i.owner_id,i.task_id,i.order_id,i.customer_id,i.used_photo_id,a.updated_at)
    AND t.last_retained_at<=i.last_retained_at)
   AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items x JOIN media.bound_delivery_photo_restore_sessions s USING(tenant_id,country,namespace_id,restore_id)
    WHERE x.asset_id=p_asset AND x.tenant_id=p_tenant AND x.country=p_country AND x.namespace_id=p_namespace AND x.anchor_sha256=i.anchor_sha256 AND x.tombstoned_at=a.updated_at
     AND x.owner_id=i.owner_id AND x.task_id=i.task_id AND x.order_id=i.order_id AND x.customer_id=i.customer_id AND x.used_photo_id=i.used_photo_id
     AND x.original_change_id=i.original_change_id AND x.provider_version_id=i.provider_version_id AND x.provider_checksum_sha256=i.provider_checksum_sha256
     AND x.derived_version_id=i.derived_version_id AND x.derived_sha256=i.derived_sha256 AND x.upload_expires_at=i.upload_expires_at AND x.last_retained_at=i.last_retained_at)
   THEN RETURN 'QUARANTINED';END IF;
  UPDATE media.bound_delivery_photo_restore_items x SET tombstoned_at=a.updated_at WHERE (x.tenant_id,x.country,x.namespace_id,x.restore_id,x.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset) AND x.tombstoned_at IS NULL;
 ELSE RETURN 'QUARANTINED';END IF;
 IF p_provider_sha IS NOT NULL AND i.current_provider_sha256 IS NULL THEN
  UPDATE media.bound_delivery_photo_restore_items x SET current_provider_sha256=p_provider_sha,provider_observed_at=p_provider_at WHERE (x.tenant_id,x.country,x.namespace_id,x.restore_id,x.asset_id)=(p_tenant,p_country,p_namespace,p_restore,p_asset);
 END IF;
 RETURN CASE WHEN coalesce(i.current_provider_sha256,p_provider_sha) IS NULL THEN 'TOMBSTONED' ELSE 'RECONCILED' END;
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'QUARANTINED';
END $$;
REVOKE ALL ON FUNCTION media.reapply_bound_delivery_photo_restore_asset(uuid,text,uuid,text,uuid,uuid,text,timestamptz) FROM PUBLIC;

CREATE FUNCTION media.finish_bound_delivery_photo_restore(p_tenant uuid,p_country text,p_namespace uuid,p_checkpoint text,p_restore_id uuid)
RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE session media.bound_delivery_photo_restore_sessions%ROWTYPE;
BEGIN
    IF NOT media.bound_delivery_photo_restore_guards_ready() OR current_setting('transaction_isolation')<>'read committed'
        OR ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_restore_id])
            AND p_country='IN' AND p_checkpoint ~ '^[0-9a-f]{64}$') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT pg_try_advisory_xact_lock(hashtextextended('media-delivery-photo-scope:'||p_tenant::text||':'||p_country,0))
        THEN RETURN 'BLOCKED'; END IF;
    SELECT r.* INTO session FROM media.bound_delivery_photo_restore_sessions r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace ORDER BY r.run_order DESC LIMIT 1;
    IF NOT FOUND OR session.checkpoint_sha256<>p_checkpoint OR session.restore_id<>p_restore_id THEN RETURN 'BLOCKED'; END IF;
    IF NOT media.bound_delivery_photo_restore_mapping_matches(session) THEN RETURN 'QUARANTINED'; END IF;
    IF session.released_at IS NOT NULL THEN RETURN 'RELEASED'; END IF;
    IF (SELECT count(*) FROM media.bound_delivery_photo_restore_items i
        JOIN media.assets a ON a.id=i.asset_id AND a.tenant_id=i.tenant_id AND a.country=i.country AND a.owner_id=i.owner_id::text
          AND a.resource_id=i.task_id::text AND a.status='DELETED' AND a.lifecycle_state='DELETED' AND a.version=4
          AND a.updated_at=i.tombstoned_at
        WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id)=(p_tenant,p_country,p_namespace,p_restore_id)
          AND i.verified_sha256 IS NOT NULL AND i.current_provider_sha256 IS NOT NULL
          AND i.provider_observed_at>=session.started_at)<>session.asset_count THEN RETURN 'QUARANTINED'; END IF;
    UPDATE media.bound_delivery_photo_restore_sessions r SET released_at=clock_timestamp()
        WHERE (r.tenant_id,r.country,r.namespace_id,r.restore_id)=(p_tenant,p_country,p_namespace,p_restore_id);
    UPDATE media.bound_delivery_photo_restore_fences f SET revision=f.revision+1
        WHERE f.tenant_id=p_tenant AND f.country=p_country;
    RETURN 'RELEASED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'QUARANTINED';
END $$;
REVOKE ALL ON FUNCTION media.finish_bound_delivery_photo_restore(uuid,text,uuid,text,uuid) FROM PUBLIC;



CREATE OR REPLACE FUNCTION media.protect_ready_delivery_photo_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_PHOTO' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL
            OR OLD.processed_at IS NOT NULL OR OLD.private_processing_version IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
        IF TG_OP='UPDATE' AND media.bound_delivery_photo_restore_tombstone_allowed(OLD,NEW) THEN RETURN NEW; END IF;
        IF TG_OP='UPDATE' AND OLD.status='READY' AND OLD.lifecycle_state='READY'
            AND NEW.status='DELETED' AND NEW.lifecycle_state='DELETED' AND NEW.version=OLD.version+1
            AND (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','updated_at'])=
                (to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','updated_at'])
            AND EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones t
                WHERE t.asset_id=OLD.id AND t.tenant_id=OLD.tenant_id AND t.country=OLD.country
                    AND t.rider_id::text=OLD.owner_id AND t.task_id::text=OLD.resource_id
                    AND t.retained_revision=OLD.version AND t.reserved_at=NEW.updated_at) THEN
            RETURN NEW;
        END IF;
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


CREATE OR REPLACE FUNCTION media.private_delivery_evidence_reference_allowed(
    p_asset uuid,p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_purpose text
) RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF (p_country IN ('IN','NG') AND p_purpose IN ('DELIVERY_SIGNATURE','DELIVERY_PHOTO') AND
        '00000000-0000-0000-0000-000000000000'::uuid <> ALL(ARRAY[p_asset,p_tenant,p_rider,p_task])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
        OR (p_purpose='DELIVERY_PHOTO' AND p_country='IN' AND NOT media.bound_delivery_photo_restore_scope_available(p_tenant,p_country))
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


CREATE OR REPLACE FUNCTION media.untombstoned_delivery_photo_reference(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstone_guard_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||p_asset::text,0)) THEN
        RETURN false;
    END IF;
    IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items restored WHERE restored.asset_id=p_asset) THEN RETURN false; END IF;
    IF EXISTS(SELECT 1 FROM media.assets WHERE id=p_asset AND purpose='DELIVERY_PHOTO' AND country='IN' AND NOT media.bound_delivery_photo_restore_scope_available(tenant_id,country)) THEN RETURN false; END IF;
    RETURN NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones WHERE asset_id=p_asset);
END $$;
REVOKE ALL ON FUNCTION media.untombstoned_delivery_photo_reference(uuid) FROM PUBLIC;


CREATE OR REPLACE FUNCTION media.bound_delivery_photo_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND media.bound_delivery_photo_restore_scope_available(p_tenant,p_country) AND media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor)
        AND media.unused_delivery_photo_tombstone_ready()
        AND EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=p_namespace AND enabled)
        AND (SELECT count(*)=8 FROM pg_trigger WHERE tgenabled='A' AND tgfoid='media.protect_bound_delivery_photo_erasure_history()'::regprocedure
            AND tgname IN('bound_photo_erasure_immutable','bound_photo_erasure_no_truncate') AND tgrelid IN('media.bound_delivery_photo_erasure_namespaces'::regclass,
                'media.bound_delivery_photo_erasure_requests'::regclass,'media.bound_delivery_photo_erasure_approvals'::regclass,'media.bound_delivery_photo_erasure_jobs'::regclass));
$$;
CREATE OR REPLACE FUNCTION media.bound_delivery_photo_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_photo_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor) AND EXISTS(
        SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=p_namespace AND journal_namespace_id=p_journal AND journal_descriptor_sha256=p_journal_descriptor AND enabled);
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text),media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text) TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text,uuid,text) TO planext4u_media_bound_photo_erasure_runtime;


CREATE FUNCTION media.initialize_delivery_photo_restore_scope() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 INSERT INTO media.bound_delivery_photo_restore_fences(tenant_id,country) VALUES(NEW.tenant_id,NEW.country) ON CONFLICT DO NOTHING;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.initialize_delivery_photo_restore_scope() FROM PUBLIC;
CREATE TRIGGER bound_photo_restore_scope_init AFTER INSERT ON media.delivery_photo_storage_namespaces FOR EACH ROW EXECUTE FUNCTION media.initialize_delivery_photo_restore_scope();
ALTER TABLE media.delivery_photo_storage_namespaces ENABLE ALWAYS TRIGGER bound_photo_restore_scope_init;
CREATE TRIGGER bound_photo_restore_asset_scope_init AFTER INSERT ON media.assets FOR EACH ROW WHEN(NEW.purpose='DELIVERY_PHOTO' AND NEW.country='IN') EXECUTE FUNCTION media.initialize_delivery_photo_restore_scope();
ALTER TABLE media.assets ENABLE ALWAYS TRIGGER bound_photo_restore_asset_scope_init;

CREATE FUNCTION media.gate_bound_delivery_photo_restore() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE images jsonb[];image jsonb;tenant uuid;country text;purpose text;
BEGIN
 IF TG_TABLE_NAME='assets' THEN
  IF TG_OP='UPDATE' AND media.bound_delivery_photo_restore_tombstone_allowed(OLD,NEW) THEN RETURN NEW;END IF;
 END IF;
 -- Pausing an erasure namespace remains possible during quarantine.
 IF TG_TABLE_NAME='bound_delivery_photo_erasure_namespaces' THEN
  IF TG_OP='UPDATE' AND NEW.enabled=false AND (to_jsonb(OLD)-'enabled')=(to_jsonb(NEW)-'enabled') THEN RETURN NEW;END IF;
 END IF;
 IF TG_OP='INSERT' THEN images:=ARRAY[to_jsonb(NEW)];ELSIF TG_OP='DELETE' THEN images:=ARRAY[to_jsonb(OLD)];ELSE images:=ARRAY[to_jsonb(OLD),to_jsonb(NEW)];END IF;
 FOREACH image IN ARRAY images LOOP
  tenant:=NULL;country:=NULL;purpose:=NULL;
  IF TG_TABLE_NAME='assets' THEN
   IF image->>'purpose'<>'DELIVERY_PHOTO' THEN CONTINUE;END IF;
   tenant:=(image->>'tenant_id')::uuid;country:=image->>'country';
  ELSIF TG_TABLE_NAME='delivery_photo_storage_namespaces' THEN tenant:=(image->>'tenant_id')::uuid;country:=image->>'country';
  ELSIF TG_TABLE_NAME='bound_delivery_photo_erasure_namespaces' THEN
   SELECT n.tenant_id,n.country INTO tenant,country FROM media.delivery_photo_storage_namespaces n WHERE n.id=(image->>'namespace_id')::uuid;
  ELSE
   SELECT a.tenant_id,a.country,a.purpose INTO tenant,country,purpose FROM media.assets a WHERE a.id=(image->>'asset_id')::uuid FOR SHARE NOWAIT;
   IF purpose IS DISTINCT FROM 'DELIVERY_PHOTO' THEN CONTINUE;END IF;
  END IF;
  IF country='IN' AND media.bound_delivery_photo_restore_scope_available(tenant,country) IS NOT TRUE THEN
   RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo scope is quarantined';
  END IF;
 END LOOP;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo restore authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.gate_bound_delivery_photo_restore() FROM PUBLIC;
DO $$ DECLARE relation text;BEGIN
 FOREACH relation IN ARRAY ARRAY['assets','upload_sessions','processing_jobs','delivery_photo_uploads','delivery_photo_storage_namespaces','bound_delivery_photo_erasure_namespaces','bound_delivery_photo_erasure_jobs'] LOOP
  EXECUTE format('CREATE TRIGGER a_bound_photo_restore_access BEFORE INSERT OR UPDATE OR DELETE ON media.%I FOR EACH ROW EXECUTE FUNCTION media.gate_bound_delivery_photo_restore()',relation);
  EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER a_bound_photo_restore_access',relation);
 END LOOP;
END $$;

CREATE FUNCTION media.bound_delivery_photo_restore_guards_ready() RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
 SELECT (SELECT count(*)=4 FROM pg_trigger WHERE tgenabled='A' AND tgfoid='media.protect_bound_delivery_photo_restore_history()'::regprocedure
  AND tgname IN('bound_photo_restore_immutable','bound_photo_restore_no_truncate') AND tgrelid IN('media.bound_delivery_photo_restore_sessions'::regclass,'media.bound_delivery_photo_restore_items'::regclass))
 AND (SELECT count(*)=7 FROM pg_trigger WHERE tgenabled='A' AND tgfoid='media.gate_bound_delivery_photo_restore()'::regprocedure AND tgname='a_bound_photo_restore_access'
  AND tgrelid IN('media.assets'::regclass,'media.upload_sessions'::regclass,'media.processing_jobs'::regclass,'media.delivery_photo_uploads'::regclass,
   'media.delivery_photo_storage_namespaces'::regclass,'media.bound_delivery_photo_erasure_namespaces'::regclass,'media.bound_delivery_photo_erasure_jobs'::regclass))
 AND (SELECT count(*)=2 FROM pg_trigger WHERE tgenabled='A' AND tgfoid='media.initialize_delivery_photo_restore_scope()'::regprocedure
  AND (tgname,tgrelid) IN(('bound_photo_restore_scope_init','media.delivery_photo_storage_namespaces'::regclass),('bound_photo_restore_asset_scope_init','media.assets'::regclass)));
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_restore_guards_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_restore_guards_ready() TO planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;

-- Ordinary pre-restore approvals cannot resume a quarantined journal history.
-- Only a separately pinned recovery path may authorize another physical attempt.
CREATE OR REPLACE FUNCTION media.enqueue_bound_delivery_photo_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_namespace uuid,p_descriptor text,p_task uuid,p_order uuid,p_customer uuid,p_used uuid,p_asset uuid,p_asset_revision bigint,p_reservation text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE req media.bound_delivery_photo_erasure_requests%ROWTYPE; approval media.bound_delivery_photo_erasure_approvals%ROWTYPE; existing media.bound_delivery_photo_erasure_requests%ROWTYPE;
    snapshot record; a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; t media.unused_delivery_photo_tombstones%ROWTYPE; j media.processing_jobs%ROWTYPE;
    control media.bound_delivery_photo_erasure_namespaces%ROWTYPE; rider uuid; days integer; f timestamptz; o timestamptz; c timestamptz; retained timestamptz; observed timestamptz; body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_country='IN' AND p_asset_revision=4 AND p_change ~ '^change-[a-f0-9]{64}$' AND p_reservation ~ '^change-[a-f0-9]{64}$' AND p_change<>p_reservation
            AND p_revision>0 AND p_catalog ~ '^[a-f0-9]{64}$' AND p_used<>p_asset AND
            '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_tenant,p_namespace,p_task,p_order,p_customer,p_used,p_asset,p_evidence])) IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items restored WHERE restored.asset_id=p_asset) THEN RETURN 'BLOCKED';END IF;
    rider:=p_subject::uuid;IF rider::text<>p_subject OR rider='00000000-0000-0000-0000-000000000000'::uuid THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0));
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0));
    IF media.bound_delivery_photo_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor) IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO control FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=p_namespace AND enabled FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    req.change_id:=p_change;req.asset_id:=p_asset;req.reservation_change_id:=p_reservation;req.tenant_id:=p_tenant;req.country:=p_country;req.rider_id:=rider;
    req.task_id:=p_task;req.order_id:=p_order;req.customer_id:=p_customer;req.used_photo_id:=p_used;req.namespace_id:=p_namespace;req.descriptor_sha256:=p_descriptor;
    req.journal_namespace_id:=control.journal_namespace_id;req.journal_descriptor_sha256:=control.journal_descriptor_sha256;
    approval.change_id:=p_change;approval.request_id:=p_change;approval.policy_revision:=p_revision;approval.evidence_id:=p_evidence;approval.catalog_fingerprint:=p_catalog;
    days:=media.bound_delivery_photo_retention_days(req,approval);IF days IS NULL THEN RETURN 'BLOCKED'; END IF;
    f:=fulfillment.lock_unused_delivery_photo_source(p_tenant,p_country,rider,p_task,p_order,p_customer,p_used,p_asset);
    o:=ordering.lock_unused_delivery_photo_retained_at(p_tenant,p_country,p_customer,p_order,p_used,p_asset);
    c:=commerce.lock_unused_delivery_photo_retained_at(p_tenant,p_country,p_customer,p_order,p_used,p_asset);
    IF f IS NULL OR o IS NULL OR c IS NULL THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO snapshot FROM media.lock_bound_delivery_photo_snapshot(p_tenant,p_country,rider,p_task,p_order,p_customer,p_used,p_asset,p_reservation,p_namespace);
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    a:=snapshot.asset;b:=snapshot.origin;t:=snapshot.tombstone;j:=snapshot.processing;
    observed:=clock_timestamp();retained:=greatest(t.last_retained_at,b.grant_expires_at,b.sealed_at,j.completed_at,f,o,c);
    IF NOT isfinite(retained) OR retained>observed-days*interval '24 hours' THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO existing FROM media.bound_delivery_photo_erasure_requests WHERE asset_id=p_asset OR change_id=p_change ORDER BY (asset_id=p_asset) DESC LIMIT 1 FOR UPDATE NOWAIT;
    IF FOUND THEN
        IF (existing.asset_id,existing.reservation_change_id,existing.tenant_id,existing.country,existing.rider_id,existing.task_id,existing.order_id,existing.customer_id,existing.used_photo_id,
                existing.namespace_id,existing.descriptor_sha256,existing.journal_namespace_id,existing.journal_descriptor_sha256)
            IS DISTINCT FROM (p_asset,p_reservation,p_tenant,p_country,rider,p_task,p_order,p_customer,p_used,p_namespace,p_descriptor,control.journal_namespace_id,control.journal_descriptor_sha256) THEN RETURN 'BLOCKED'; END IF;
        IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_approvals WHERE change_id=p_change AND request_id=existing.change_id AND policy_revision=p_revision AND evidence_id=p_evidence AND catalog_fingerprint=p_catalog) THEN RETURN 'QUEUED'; END IF;
        IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_jobs WHERE asset_id=p_asset AND completed_at IS NOT NULL)
            OR EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_approvals WHERE request_id=existing.change_id AND policy_revision>=p_revision) THEN RETURN 'BLOCKED'; END IF;
        INSERT INTO media.bound_delivery_photo_erasure_approvals VALUES(p_change,existing.change_id,p_revision,p_evidence,p_catalog);
        UPDATE media.bound_delivery_photo_erasure_jobs SET next_attempt_at=observed WHERE asset_id=p_asset AND completed_at IS NULL;
        RETURN 'QUEUED';
    END IF;
    req.queued_at:=observed;
    INSERT INTO media.bound_delivery_photo_erasure_requests SELECT req.*;
    INSERT INTO media.bound_delivery_photo_erasure_approvals SELECT approval.*;
    body:=jsonb_build_array('P4U_BOUND_PHOTO_RESERVATION_V1',p_change,p_reservation,p_tenant,p_country,rider,p_task,p_order,p_customer,p_used,p_asset,p_namespace,p_descriptor,
        control.journal_namespace_id,control.journal_descriptor_sha256,b.original_key,b.original_version_id,b.grant_checksum_sha256,b.derived_version_id,b.derived_checksum_sha256,
        b.derived_content_type,b.derived_size_bytes,extract(epoch FROM b.grant_created_at),extract(epoch FROM b.grant_expires_at),extract(epoch FROM b.sealed_at),extract(epoch FROM t.reserved_at),extract(epoch FROM retained))::text;
    INSERT INTO media.bound_delivery_photo_erasure_jobs(asset_id,request_id,original_version_id,original_sha256,derived_version_id,derived_sha256,content_type,size_bytes,grant_created_at,grant_expires_at,sealed_at,tombstoned_at,last_retained_at,reservation_record,reservation_sha256,next_attempt_at)
        VALUES(p_asset,p_change,b.original_version_id,b.grant_checksum_sha256,b.derived_version_id,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.grant_created_at,b.grant_expires_at,b.sealed_at,t.reserved_at,retained,body,encode(sha256(convert_to(body,'UTF8')),'hex'),observed);
    RETURN 'QUEUED';
EXCEPTION WHEN invalid_text_representation OR undefined_function OR undefined_table OR insufficient_privilege OR lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_bound_delivery_photo_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint,text) TO planext4u_admin_runtime;

CREATE OR REPLACE FUNCTION media.claim_bound_delivery_photo_erasure(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_token uuid,p_drain integer)
RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE claimed uuid; observed timestamptz:=clock_timestamp();
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_token<>'00000000-0000-0000-0000-000000000000'::uuid AND p_drain BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN NULL; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF media.bound_delivery_photo_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor) IS NOT TRUE THEN RETURN NULL; END IF;
    WITH due AS(SELECT j.asset_id FROM media.bound_delivery_photo_erasure_jobs j JOIN media.bound_delivery_photo_erasure_requests r ON r.change_id=j.request_id
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.namespace_id=p_namespace AND r.descriptor_sha256=p_descriptor AND j.completed_at IS NULL
            AND NOT EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items restored WHERE restored.asset_id=j.asset_id)
            AND j.next_attempt_at<=observed AND (j.lease_until IS NULL OR j.lease_until<=observed) AND j.grant_expires_at+make_interval(secs=>p_drain)<=observed
        ORDER BY j.next_attempt_at,j.asset_id LIMIT 1 FOR UPDATE OF j SKIP LOCKED)
    UPDATE media.bound_delivery_photo_erasure_jobs j SET lease_token=p_token,leased_at=observed,lease_until=observed+interval '90 seconds',lease_drain_seconds=p_drain,attempts=least(j.attempts,1000000)+1
        FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id INTO claimed;
    RETURN claimed;
EXCEPTION WHEN unique_violation THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.claim_bound_delivery_photo_erasure(uuid,text,uuid,text,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_bound_delivery_photo_erasure(uuid,text,uuid,text,uuid,integer) TO planext4u_media_bound_photo_erasure_runtime;

CREATE OR REPLACE FUNCTION media.authorize_bound_delivery_photo_erasure_job(p_asset uuid,p_token uuid,p_drain integer)
RETURNS TABLE(asset_id uuid,tenant_id uuid,country text,owner_id text,task_id uuid,order_id uuid,customer_id uuid,used_photo_id uuid,asset_version bigint,content_type text,size_bytes bigint,
    namespace_id uuid,descriptor_sha256 text,journal_namespace_id uuid,journal_descriptor_sha256 text,derived_key text,original_version_id text,original_sha256 text,derived_version_id text,derived_sha256 text,
    grant_created_at timestamptz,grant_expires_at timestamptz,sealed_at timestamptz,last_retained_at timestamptz,cutoff timestamptz,authorized_at timestamptz,reservation_change_id text,request_id text,authority_change_id text,
    policy_revision bigint,evidence_id uuid,catalog_fingerprint text,reservation_record text,reservation_sha256 text,attempt_record text,attempt_sha256 text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE req media.bound_delivery_photo_erasure_requests%ROWTYPE; job media.bound_delivery_photo_erasure_jobs%ROWTYPE; approval media.bound_delivery_photo_erasure_approvals%ROWTYPE;
    snapshot record; a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; t media.unused_delivery_photo_tombstones%ROWTYPE;
    days integer; f timestamptz; o timestamptz; c timestamptz; cutoff_at timestamptz; body text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_drain BETWEEN 1 AND 86400 AND '00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[p_asset,p_token])) IS NOT TRUE THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0));
    IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items restored WHERE restored.asset_id=p_asset) THEN RETURN;END IF;
    SELECT * INTO job FROM media.bound_delivery_photo_erasure_jobs j WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.lease_drain_seconds=p_drain AND j.completed_at IS NULL;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT * INTO req FROM media.bound_delivery_photo_erasure_requests r WHERE r.change_id=job.request_id;
    IF NOT FOUND OR media.bound_delivery_photo_erasure_ready(req.tenant_id,req.country,req.namespace_id,req.descriptor_sha256,req.journal_namespace_id,req.journal_descriptor_sha256) IS NOT TRUE THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||req.tenant_id::text,0));
    SELECT * INTO approval FROM media.bound_delivery_photo_erasure_approvals ap WHERE ap.request_id=req.change_id ORDER BY ap.policy_revision DESC LIMIT 1;
    IF NOT FOUND THEN RETURN; END IF;
    days:=media.bound_delivery_photo_retention_days(req,approval);IF days IS NULL THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_delivery_photo_erasure_namespaces n WHERE n.namespace_id=req.namespace_id AND n.enabled AND n.journal_namespace_id=req.journal_namespace_id AND n.journal_descriptor_sha256=req.journal_descriptor_sha256 FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    f:=fulfillment.lock_unused_delivery_photo_source(req.tenant_id,req.country,req.rider_id,req.task_id,req.order_id,req.customer_id,req.used_photo_id,p_asset);
    o:=ordering.lock_unused_delivery_photo_retained_at(req.tenant_id,req.country,req.customer_id,req.order_id,req.used_photo_id,p_asset);
    c:=commerce.lock_unused_delivery_photo_retained_at(req.tenant_id,req.country,req.customer_id,req.order_id,req.used_photo_id,p_asset);
    cutoff_at:=job.leased_at-days*interval '24 hours';
    IF f IS NULL OR o IS NULL OR c IS NULL OR greatest(f,o,c,job.last_retained_at)>cutoff_at OR job.grant_expires_at+make_interval(secs=>p_drain)>job.leased_at THEN RETURN; END IF;
    SELECT * INTO snapshot FROM media.lock_bound_delivery_photo_snapshot(req.tenant_id,req.country,req.rider_id,req.task_id,req.order_id,req.customer_id,req.used_photo_id,p_asset,req.reservation_change_id,req.namespace_id);
    IF NOT FOUND THEN RETURN; END IF;
    a:=snapshot.asset;b:=snapshot.origin;t:=snapshot.tombstone;
    IF (b.original_version_id,b.grant_checksum_sha256,b.derived_version_id,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.grant_created_at,b.grant_expires_at,b.sealed_at,t.reserved_at)
        IS DISTINCT FROM (job.original_version_id,job.original_sha256,job.derived_version_id,job.derived_sha256,job.content_type,job.size_bytes,job.grant_created_at,job.grant_expires_at,job.sealed_at,job.tombstoned_at) THEN RETURN; END IF;
    PERFORM 1 FROM media.bound_delivery_photo_erasure_jobs j WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL AND j.leased_at=job.leased_at AND j.lease_until>clock_timestamp()+interval '15 seconds' FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    body:=jsonb_build_array('P4U_BOUND_PHOTO_ATTEMPT_V1',job.reservation_sha256,p_asset,p_token,req.change_id,approval.change_id,approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint,
        req.journal_namespace_id,req.journal_descriptor_sha256,extract(epoch FROM job.leased_at),extract(epoch FROM cutoff_at),p_drain)::text;
    RETURN QUERY SELECT p_asset,req.tenant_id,req.country,req.rider_id::text,req.task_id,req.order_id,req.customer_id,req.used_photo_id,4::bigint,job.content_type,job.size_bytes,
        req.namespace_id,req.descriptor_sha256,req.journal_namespace_id,req.journal_descriptor_sha256,a.object_key,job.original_version_id,job.original_sha256,job.derived_version_id,job.derived_sha256,
        job.grant_created_at,job.grant_expires_at,job.sealed_at,job.last_retained_at,cutoff_at,job.leased_at,req.reservation_change_id,req.change_id,approval.change_id,approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint,
        job.reservation_record,job.reservation_sha256,body,encode(sha256(convert_to(body,'UTF8')),'hex');
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.authorize_bound_delivery_photo_erasure_job(uuid,uuid,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.authorize_bound_delivery_photo_erasure_job(uuid,uuid,integer) TO planext4u_media_bound_photo_erasure_runtime;

CREATE OR REPLACE FUNCTION media.bound_delivery_photo_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE WHEN NOT media.bound_delivery_photo_restore_scope_available(r.tenant_id,r.country)
        OR (j.completed_at IS NULL AND EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_items restored WHERE restored.asset_id=j.asset_id)) THEN 'BLOCKED' WHEN j.completed_at IS NOT NULL THEN 'VERIFIED' WHEN j.lease_until>clock_timestamp() THEN 'RUNNING' ELSE j.last_status END
    FROM media.bound_delivery_photo_erasure_approvals ap JOIN media.bound_delivery_photo_erasure_requests r ON r.change_id=ap.request_id
    JOIN media.bound_delivery_photo_erasure_jobs j ON j.request_id=r.change_id WHERE p_country='IN' AND ap.change_id=p_change AND r.tenant_id=p_tenant AND r.country=p_country;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) TO planext4u_admin_runtime;
RESET ROLE;
