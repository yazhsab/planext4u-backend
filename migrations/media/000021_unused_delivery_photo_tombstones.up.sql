SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE TABLE media.unused_delivery_photo_tombstones (
    asset_id uuid PRIMARY KEY REFERENCES media.assets(id),
    change_id text NOT NULL UNIQUE CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country='IN'),
    rider_id uuid NOT NULL,
    task_id uuid NOT NULL,
    order_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    used_photo_id uuid NOT NULL CHECK (used_photo_id<>asset_id),
    retained_revision bigint NOT NULL CHECK (retained_revision=3),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_fingerprint text NOT NULL CHECK (catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    last_retained_at timestamptz NOT NULL CHECK (isfinite(last_retained_at)),
    cutoff_at timestamptz NOT NULL CHECK (isfinite(cutoff_at)),
    reserved_at timestamptz NOT NULL CHECK (isfinite(reserved_at)),
    CHECK (last_retained_at<=cutoff_at AND cutoff_at<=reserved_at)
);
REVOKE ALL ON media.unused_delivery_photo_tombstones FROM PUBLIC;

CREATE FUNCTION media.protect_unused_delivery_photo_tombstone()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo tombstone is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_unused_delivery_photo_tombstone() FROM PUBLIC;
CREATE TRIGGER private_delivery_photo_tombstone_immutable BEFORE UPDATE OR DELETE ON media.unused_delivery_photo_tombstones
    FOR EACH ROW EXECUTE FUNCTION media.protect_unused_delivery_photo_tombstone();
CREATE TRIGGER private_delivery_photo_tombstone_no_truncate BEFORE TRUNCATE ON media.unused_delivery_photo_tombstones
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_unused_delivery_photo_tombstone();
ALTER TABLE media.unused_delivery_photo_tombstones ENABLE ALWAYS TRIGGER private_delivery_photo_tombstone_immutable;
ALTER TABLE media.unused_delivery_photo_tombstones ENABLE ALWAYS TRIGGER private_delivery_photo_tombstone_no_truncate;

CREATE FUNCTION media.protect_unused_delivery_photo_upload()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE ids uuid[];
BEGIN
    IF TG_OP='INSERT' THEN ids:=ARRAY[NEW.asset_id];
    ELSIF TG_OP='DELETE' THEN ids:=ARRAY[OLD.asset_id];
    ELSE ids:=ARRAY[OLD.asset_id,NEW.asset_id]; END IF;
    PERFORM 1 FROM media.assets a WHERE a.id=ANY(ids) AND a.purpose='DELIVERY_PHOTO' ORDER BY a.id FOR SHARE NOWAIT;
    IF EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones WHERE asset_id=ANY(ids)) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='reserved delivery photo upload is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo upload authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.protect_unused_delivery_photo_upload() FROM PUBLIC;
CREATE TRIGGER protect_unused_delivery_photo_upload BEFORE INSERT OR UPDATE OR DELETE ON media.upload_sessions
    FOR EACH ROW EXECUTE FUNCTION media.protect_unused_delivery_photo_upload();
ALTER TABLE media.upload_sessions ENABLE ALWAYS TRIGGER protect_unused_delivery_photo_upload;

CREATE VIEW media.unused_delivery_photo_tombstone_guard_installed AS
    SELECT count(*)=5 AS installed FROM pg_trigger t WHERE t.tgenabled='A'
      AND (t.tgrelid,t.tgname,t.tgfoid) IN (
        ('media.assets'::regclass,'protect_ready_delivery_photo_asset','media.protect_ready_delivery_photo_asset()'::regprocedure),
        ('media.processing_jobs'::regclass,'protect_ready_delivery_photo_processing','media.protect_ready_delivery_photo_processing()'::regprocedure),
        ('media.upload_sessions'::regclass,'protect_unused_delivery_photo_upload','media.protect_unused_delivery_photo_upload()'::regprocedure),
        ('media.unused_delivery_photo_tombstones'::regclass,'private_delivery_photo_tombstone_immutable','media.protect_unused_delivery_photo_tombstone()'::regprocedure),
        ('media.unused_delivery_photo_tombstones'::regclass,'private_delivery_photo_tombstone_no_truncate','media.protect_unused_delivery_photo_tombstone()'::regprocedure)
      );
REVOKE ALL ON media.unused_delivery_photo_tombstone_guard_installed FROM PUBLIC;

-- Ordering and Commerce historically allow opaque references without a
-- Media row. Preserve that behavior, but never accept an exact tombstone.
-- READ COMMITTED is mandatory so a snapshot predating both the asset and
-- tombstone cannot incorrectly treat an erased identifier as absent.
CREATE FUNCTION media.untombstoned_delivery_photo_reference(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstone_guard_installed WHERE installed IS TRUE)
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature:'||p_asset::text,0)) THEN
        RETURN false;
    END IF;
    RETURN NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones WHERE asset_id=p_asset);
END $$;
REVOKE ALL ON FUNCTION media.untombstoned_delivery_photo_reference(uuid) FROM PUBLIC;

CREATE FUNCTION media.has_unused_delivery_photo_tombstone_history()
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones);
$$;
REVOKE ALL ON FUNCTION media.has_unused_delivery_photo_tombstone_history() FROM PUBLIC;
GRANT USAGE ON SCHEMA media TO planext4u_commerce_owner,planext4u_ordering_owner;
GRANT EXECUTE ON FUNCTION media.untombstoned_delivery_photo_reference(uuid),media.has_unused_delivery_photo_tombstone_history()
    TO planext4u_commerce_owner,planext4u_ordering_owner;

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_photo_asset()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_PHOTO' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL
            OR OLD.processed_at IS NOT NULL OR OLD.private_processing_version IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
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

-- Solely a logical reservation. No worker lease, provider authorization or
-- provider mutation capability is granted by this function or migration.
CREATE FUNCTION media.reserve_unused_delivery_photo_tombstone(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_task uuid,p_order uuid,p_customer uuid,p_used uuid,p_asset uuid,p_asset_revision bigint
) RETURNS text LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE
    current_asset media.assets%ROWTYPE;
    upload media.upload_sessions%ROWTYPE;
    job media.processing_jobs%ROWTYPE;
    existing media.unused_delivery_photo_tombstones%ROWTYPE;
    days integer;
    f_closed timestamptz;
    o_closed timestamptz;
    c_receipt timestamptz;
    observed timestamptz;
    retained_at timestamptz;
    cutoff timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR (p_country='IN' AND p_used<>p_asset AND p_asset_revision=3
            AND p_change ~ '^change-[a-f0-9]{64}$' AND p_revision>0 AND p_catalog ~ '^[a-f0-9]{64}$'
            AND '00000000-0000-0000-0000-000000000000'::uuid<>
                ALL(ARRAY[p_tenant,p_rider,p_evidence,p_task,p_order,p_customer,p_used,p_asset])) IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0))
        OR NOT EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstone_guard_installed WHERE installed IS TRUE)
        OR NOT EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE) THEN
        RETURN 'BLOCKED';
    END IF;
    IF admin.unused_delivery_photo_tombstone_approved(p_tenant,p_country,p_rider,p_change,p_revision,p_evidence,
        p_task,p_order,p_customer,p_used,p_asset,p_asset_revision) IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_rider::text,
        p_revision,p_evidence,p_catalog,'media.private_assets');
    IF days IS NULL OR identity.scoped_account_erasure_subject_effective(p_tenant,p_rider::text) IS NOT TRUE THEN
        RETURN 'BLOCKED';
    END IF;

    f_closed:=fulfillment.lock_unused_delivery_photo_source(p_tenant,p_country,p_rider,p_task,p_order,p_customer,p_used,p_asset);
    IF f_closed IS NULL THEN RETURN 'BLOCKED'; END IF;
    o_closed:=ordering.lock_unused_delivery_photo_retained_at(p_tenant,p_country,p_customer,p_order,p_used,p_asset);
    IF o_closed IS NULL THEN RETURN 'BLOCKED'; END IF;
    c_receipt:=commerce.lock_unused_delivery_photo_retained_at(p_tenant,p_country,p_customer,p_order,p_used,p_asset);
    IF c_receipt IS NULL THEN RETURN 'BLOCKED'; END IF;

    SELECT t.* INTO existing FROM media.unused_delivery_photo_tombstones t WHERE t.asset_id=p_asset OR t.change_id=p_change
        ORDER BY (t.asset_id=p_asset) DESC LIMIT 1;
    IF FOUND THEN
        IF (existing.asset_id,existing.change_id,existing.tenant_id,existing.country,existing.rider_id,existing.task_id,
                existing.order_id,existing.customer_id,existing.used_photo_id,existing.retained_revision,existing.policy_revision,
                existing.evidence_id,existing.catalog_fingerprint)
            IS NOT DISTINCT FROM (p_asset,p_change,p_tenant,p_country,p_rider,p_task,p_order,p_customer,p_used,
                p_asset_revision,p_revision,p_evidence,p_catalog)
            AND existing.last_retained_at>=greatest(f_closed,o_closed,c_receipt)
            AND existing.last_retained_at<=clock_timestamp()-days*interval '24 hours'
            AND EXISTS (SELECT 1 FROM media.assets a WHERE a.id=p_asset AND a.status='DELETED'
                AND a.lifecycle_state='DELETED' AND a.version=p_asset_revision+1 AND a.updated_at=existing.reserved_at) THEN
            RETURN 'PROVIDER_PROOF_REQUIRED';
        END IF;
        RETURN 'BLOCKED';
    END IF;

    SELECT a.* INTO current_asset FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_rider::text AND a.resource_id=p_task::text AND a.version=p_asset_revision
        AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL' AND a.status='READY' AND a.lifecycle_state='READY'
        AND a.rejected_code IS NULL AND a.private_processing_version='private-v1' AND a.visual_processing_version IS NULL
        AND a.processing_source_sha256 IS NOT NULL AND a.object_key='tenants/'||p_tenant::text||'/owners/'||p_rider::text||
            '/media/'||p_asset::text||'/private-v1/'||a.processing_source_sha256
        AND a.content_type IN ('image/png','image/jpeg') AND a.size_bytes BETWEEN 1 AND 10485760
        AND isfinite(a.created_at) AND isfinite(a.ready_at)
        AND isfinite(a.processed_at) AND isfinite(a.upload_expires_at) AND isfinite(a.updated_at)
        AND a.created_at<=a.processed_at AND a.processed_at<=a.ready_at AND a.ready_at<=a.updated_at
        AND a.upload_expires_at>a.created_at
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;
    SELECT u.* INTO upload FROM media.upload_sessions u WHERE u.id=p_asset AND u.asset_id=p_asset
        AND u.created_at=current_asset.created_at AND u.expires_at=current_asset.upload_expires_at
        AND u.completed_at=current_asset.ready_at FOR UPDATE NOWAIT;
    IF NOT FOUND OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=p_asset AND u.id<>p_asset) THEN
        RETURN 'BLOCKED';
    END IF;
    SELECT j.* INTO job FROM media.processing_jobs j WHERE j.asset_id=p_asset AND j.tenant_id=p_tenant AND j.country=p_country
        AND j.owner_id=p_rider::text AND j.attempts>0 AND j.lease_token IS NULL AND j.lease_until IS NULL
        AND isfinite(j.created_at) AND isfinite(j.completed_at)
        AND j.created_at BETWEEN current_asset.created_at AND current_asset.processed_at
        AND j.completed_at>=current_asset.ready_at FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN 'BLOCKED'; END IF;

    observed:=clock_timestamp();
    retained_at:=greatest(f_closed,o_closed,c_receipt,current_asset.updated_at,upload.expires_at,job.completed_at);
    cutoff:=observed-days*interval '24 hours';
    IF NOT isfinite(retained_at) OR retained_at>cutoff THEN RETURN 'BLOCKED'; END IF;

    INSERT INTO media.unused_delivery_photo_tombstones(asset_id,change_id,tenant_id,country,rider_id,task_id,order_id,
        customer_id,used_photo_id,retained_revision,policy_revision,evidence_id,catalog_fingerprint,last_retained_at,cutoff_at,reserved_at)
    VALUES(p_asset,p_change,p_tenant,p_country,p_rider,p_task,p_order,p_customer,p_used,p_asset_revision,p_revision,p_evidence,p_catalog,
        retained_at,cutoff,observed);
    UPDATE media.assets SET status='DELETED',lifecycle_state='DELETED',version=p_asset_revision+1,updated_at=observed
        WHERE id=p_asset AND version=p_asset_revision;
    IF NOT FOUND THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo changed before reservation'; END IF;
    RETURN 'PROVIDER_PROOF_REQUIRED';
EXCEPTION WHEN undefined_function OR undefined_table OR invalid_schema_name OR insufficient_privilege
    OR lock_not_available OR serialization_failure OR unique_violation OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.reserve_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint) FROM PUBLIC;
-- This readiness concerns governed logical reservation only. Storage purge
-- and restore admission require independent original/derived provider proof.
CREATE FUNCTION media.unused_delivery_photo_tombstone_ready()
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    RETURN current_user='planext4u_media_owner'
        AND EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstone_guard_installed WHERE installed IS TRUE)
        AND EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
        AND EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed IS TRUE)
        AND ordering.unused_delivery_photo_fences_ready() IS TRUE
        AND commerce.unused_delivery_photo_fences_ready() IS TRUE
        AND NOT has_table_privilege('planext4u_admin_runtime','media.unused_delivery_photo_tombstones','INSERT,UPDATE,DELETE,TRUNCATE')
        AND NOT has_table_privilege('planext4u_admin_runtime','media.assets','INSERT,UPDATE,DELETE,TRUNCATE');
EXCEPTION WHEN undefined_function OR undefined_table OR invalid_schema_name OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.unused_delivery_photo_tombstone_ready() FROM PUBLIC;

CREATE FUNCTION media.execute_unused_delivery_photo_tombstone(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
    p_task uuid,p_order uuid,p_customer uuid,p_used uuid,p_asset uuid,p_asset_revision bigint
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_country IS DISTINCT FROM 'IN' OR media.unused_delivery_photo_tombstone_ready() IS NOT TRUE THEN
        RETURN 'BLOCKED';
    END IF;
    RETURN media.reserve_unused_delivery_photo_tombstone(p_tenant,p_country,p_rider,p_change,p_revision,p_evidence,p_catalog,
        p_task,p_order,p_customer,p_used,p_asset,p_asset_revision);
END $$;
REVOKE ALL ON FUNCTION media.execute_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint) FROM PUBLIC;

-- Redacted immutable receipt lookup remains available during execution pause.
CREATE FUNCTION media.unused_delivery_photo_tombstone_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT 'PROVIDER_PROOF_REQUIRED'::text FROM media.unused_delivery_photo_tombstones
    WHERE p_country='IN' AND tenant_id=p_tenant AND country=p_country AND change_id=p_change;
$$;
REVOKE ALL ON FUNCTION media.unused_delivery_photo_tombstone_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.unused_delivery_photo_tombstone_ready(),
    media.execute_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint),
    media.unused_delivery_photo_tombstone_status(uuid,text,text) TO planext4u_admin_runtime;

RESET ROLE;
