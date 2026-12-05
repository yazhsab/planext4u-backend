SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
DO $$ BEGIN IF EXISTS(SELECT 1 FROM media.bound_delivery_photo_restore_sessions) THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo restore history prevents rollback';END IF;END $$;
DO $$ DECLARE relation text;BEGIN FOREACH relation IN ARRAY ARRAY['assets','upload_sessions','processing_jobs','delivery_photo_uploads','delivery_photo_storage_namespaces','bound_delivery_photo_erasure_namespaces','bound_delivery_photo_erasure_jobs'] LOOP EXECUTE format('DROP TRIGGER a_bound_photo_restore_access ON media.%I',relation);END LOOP;END $$;
DROP TRIGGER bound_photo_restore_scope_init ON media.delivery_photo_storage_namespaces;
DROP TRIGGER bound_photo_restore_asset_scope_init ON media.assets;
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
CREATE OR REPLACE FUNCTION media.untombstoned_delivery_photo_reference(p_asset uuid)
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
CREATE OR REPLACE FUNCTION media.bound_delivery_photo_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor)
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
    SELECT CASE WHEN j.completed_at IS NOT NULL THEN 'VERIFIED' WHEN j.lease_until>clock_timestamp() THEN 'RUNNING' ELSE j.last_status END
    FROM media.bound_delivery_photo_erasure_approvals ap JOIN media.bound_delivery_photo_erasure_requests r ON r.change_id=ap.request_id
    JOIN media.bound_delivery_photo_erasure_jobs j ON j.request_id=r.change_id WHERE p_country='IN' AND ap.change_id=p_change AND r.tenant_id=p_tenant AND r.country=p_country;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) TO planext4u_admin_runtime;
DROP FUNCTION media.bound_delivery_photo_restore_checkpoint_ready(uuid,text,uuid,text,uuid,text,bigint,text,text,uuid),media.bound_delivery_photo_restore_required_scopes(),media.begin_bound_delivery_photo_restore(uuid,text,uuid,text,uuid,text,bigint,text,text,jsonb,uuid),media.reapply_bound_delivery_photo_restore_asset(uuid,text,uuid,text,uuid,uuid,text,timestamptz),media.finish_bound_delivery_photo_restore(uuid,text,uuid,text,uuid),media.bound_delivery_photo_restore_tombstone_allowed(media.assets,media.assets),media.bound_delivery_photo_restore_mapping_matches(media.bound_delivery_photo_restore_sessions),media.bound_delivery_photo_restore_scope_available(uuid,text),media.gate_bound_delivery_photo_restore(),media.initialize_delivery_photo_restore_scope(),media.bound_delivery_photo_restore_guards_ready();
DROP TABLE media.bound_delivery_photo_restore_items,media.bound_delivery_photo_restore_sessions,media.bound_delivery_photo_restore_fences;
DROP FUNCTION media.protect_bound_delivery_photo_restore_history();
RESET ROLE;
