SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

-- Provision only after independently protected journal and restore acceptance.
CREATE TABLE media.bound_delivery_photo_erasure_namespaces(
    namespace_id uuid PRIMARY KEY REFERENCES media.delivery_photo_storage_namespaces(id),
    journal_namespace_id uuid NOT NULL CHECK(journal_namespace_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    journal_descriptor_sha256 text NOT NULL CHECK(journal_descriptor_sha256 ~ '^[a-f0-9]{64}$' AND journal_descriptor_sha256<>repeat('0',64)),
    enabled boolean NOT NULL DEFAULT false,
    CHECK(namespace_id<>journal_namespace_id)
);
CREATE TABLE media.bound_delivery_photo_erasure_requests(
    change_id text PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
    asset_id uuid NOT NULL UNIQUE REFERENCES media.delivery_photo_uploads(asset_id),
    reservation_change_id text NOT NULL UNIQUE REFERENCES media.unused_delivery_photo_tombstones(change_id),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK(country='IN'),
    rider_id uuid NOT NULL,
    task_id uuid NOT NULL,
    order_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    used_photo_id uuid NOT NULL CHECK(used_photo_id<>asset_id),
    namespace_id uuid NOT NULL REFERENCES media.bound_delivery_photo_erasure_namespaces(namespace_id),
    descriptor_sha256 text NOT NULL CHECK(descriptor_sha256 ~ '^[a-f0-9]{64}$'),
    journal_namespace_id uuid NOT NULL,
    journal_descriptor_sha256 text NOT NULL CHECK(journal_descriptor_sha256 ~ '^[a-f0-9]{64}$'),
    queued_at timestamptz NOT NULL CHECK(isfinite(queued_at)),
    CHECK('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[asset_id,tenant_id,rider_id,task_id,order_id,customer_id,used_photo_id]))
);
CREATE TABLE media.bound_delivery_photo_erasure_approvals(
    change_id text PRIMARY KEY CHECK(change_id ~ '^change-[a-f0-9]{64}$'),
    request_id text NOT NULL REFERENCES media.bound_delivery_photo_erasure_requests(change_id),
    policy_revision bigint NOT NULL CHECK(policy_revision>0),
    evidence_id uuid NOT NULL CHECK(evidence_id<>'00000000-0000-0000-0000-000000000000'::uuid),
    catalog_fingerprint text NOT NULL CHECK(catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    UNIQUE(request_id,policy_revision),UNIQUE(request_id,change_id)
);
CREATE TABLE media.bound_delivery_photo_erasure_jobs(
    asset_id uuid PRIMARY KEY REFERENCES media.delivery_photo_uploads(asset_id),
    request_id text NOT NULL UNIQUE REFERENCES media.bound_delivery_photo_erasure_requests(change_id),
    original_version_id text NOT NULL CHECK(octet_length(original_version_id) BETWEEN 1 AND 1024 AND lower(original_version_id)<>'null' AND original_version_id COLLATE "C" ~ '^[!-~]+$'),
    original_sha256 text NOT NULL CHECK(original_sha256 ~ '^[a-f0-9]{64}$'),
    derived_version_id text NOT NULL CHECK(octet_length(derived_version_id) BETWEEN 1 AND 1024 AND lower(derived_version_id)<>'null' AND derived_version_id COLLATE "C" ~ '^[!-~]+$'),
    derived_sha256 text NOT NULL CHECK(derived_sha256 ~ '^[a-f0-9]{64}$'),
    content_type text NOT NULL CHECK(content_type IN('image/png','image/jpeg')),
    size_bytes bigint NOT NULL CHECK(size_bytes BETWEEN 1 AND 10485760),
    grant_created_at timestamptz NOT NULL CHECK(isfinite(grant_created_at)),
    grant_expires_at timestamptz NOT NULL CHECK(isfinite(grant_expires_at)),
    sealed_at timestamptz NOT NULL CHECK(isfinite(sealed_at)),
    tombstoned_at timestamptz NOT NULL CHECK(isfinite(tombstoned_at)),
    last_retained_at timestamptz NOT NULL CHECK(isfinite(last_retained_at)),
    reservation_record text NOT NULL CHECK(octet_length(reservation_record) BETWEEN 1 AND 8192),
    reservation_sha256 text NOT NULL CHECK(reservation_sha256=encode(sha256(convert_to(reservation_record,'UTF8')),'hex')),
    next_attempt_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
    lease_token uuid UNIQUE,leased_at timestamptz,lease_until timestamptz,
    lease_drain_seconds integer CHECK(lease_drain_seconds BETWEEN 1 AND 86400),
    last_status text NOT NULL DEFAULT 'QUEUED' CHECK(last_status IN('QUEUED','RETRY','BLOCKED','VERIFIED')),
    completed_at timestamptz,
    verified_under_change_id text,verified_attempt_sha256 text CHECK(verified_attempt_sha256 ~ '^[a-f0-9]{64}$'),
    pending_journal_receipt_sha256 text CHECK(pending_journal_receipt_sha256 ~ '^[a-f0-9]{64}$'),
    verified_journal_receipt_sha256 text CHECK(verified_journal_receipt_sha256 ~ '^[a-f0-9]{64}$'),
    FOREIGN KEY(request_id,verified_under_change_id) REFERENCES media.bound_delivery_photo_erasure_approvals(request_id,change_id),
    CHECK(grant_expires_at>grant_created_at AND sealed_at>=grant_created_at AND tombstoned_at>=sealed_at AND last_retained_at>=greatest(grant_expires_at,sealed_at)),
    CHECK((lease_token IS NULL AND leased_at IS NULL AND lease_until IS NULL AND lease_drain_seconds IS NULL) OR
        (lease_token IS NOT NULL AND leased_at IS NOT NULL AND lease_until>leased_at AND lease_drain_seconds IS NOT NULL)),
    CHECK((completed_at IS NOT NULL)=(last_status='VERIFIED')),
    CHECK(CASE WHEN completed_at IS NULL THEN verified_under_change_id IS NULL AND verified_attempt_sha256 IS NULL AND pending_journal_receipt_sha256 IS NULL AND verified_journal_receipt_sha256 IS NULL
        ELSE lease_token IS NULL AND verified_under_change_id IS NOT NULL AND verified_attempt_sha256 IS NOT NULL AND pending_journal_receipt_sha256 IS NOT NULL
            AND verified_journal_receipt_sha256 IS NOT NULL AND pending_journal_receipt_sha256<>verified_journal_receipt_sha256 END)
);
CREATE INDEX bound_delivery_photo_erasure_due_idx ON media.bound_delivery_photo_erasure_jobs(next_attempt_at,asset_id) WHERE completed_at IS NULL;
REVOKE ALL ON media.bound_delivery_photo_erasure_namespaces,media.bound_delivery_photo_erasure_requests,media.bound_delivery_photo_erasure_approvals,media.bound_delivery_photo_erasure_jobs FROM PUBLIC;

CREATE FUNCTION media.protect_bound_delivery_photo_erasure_history() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' THEN
        IF TG_TABLE_NAME='bound_delivery_photo_erasure_namespaces' AND (to_jsonb(OLD)-'enabled')=(to_jsonb(NEW)-'enabled') THEN RETURN NEW; END IF;
        IF TG_TABLE_NAME='bound_delivery_photo_erasure_jobs' AND OLD.completed_at IS NULL AND
            (to_jsonb(OLD)-ARRAY['next_attempt_at','attempts','lease_token','leased_at','lease_until','lease_drain_seconds','last_status','completed_at','verified_under_change_id','verified_attempt_sha256','pending_journal_receipt_sha256','verified_journal_receipt_sha256'])=
            (to_jsonb(NEW)-ARRAY['next_attempt_at','attempts','lease_token','leased_at','lease_until','lease_drain_seconds','last_status','completed_at','verified_under_change_id','verified_attempt_sha256','pending_journal_receipt_sha256','verified_journal_receipt_sha256']) THEN RETURN NEW; END IF;
    END IF;
    RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery photo erasure history is immutable';
END $$;
REVOKE ALL ON FUNCTION media.protect_bound_delivery_photo_erasure_history() FROM PUBLIC;
DO $$ DECLARE relation text; BEGIN
    FOREACH relation IN ARRAY ARRAY['bound_delivery_photo_erasure_namespaces','bound_delivery_photo_erasure_requests','bound_delivery_photo_erasure_approvals','bound_delivery_photo_erasure_jobs'] LOOP
        EXECUTE format('CREATE TRIGGER bound_photo_erasure_immutable BEFORE UPDATE OR DELETE ON media.%I FOR EACH ROW EXECUTE FUNCTION media.protect_bound_delivery_photo_erasure_history()',relation);
        EXECUTE format('CREATE TRIGGER bound_photo_erasure_no_truncate BEFORE TRUNCATE ON media.%I FOR EACH STATEMENT EXECUTE FUNCTION media.protect_bound_delivery_photo_erasure_history()',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_photo_erasure_immutable',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER bound_photo_erasure_no_truncate',relation);
    END LOOP;
END $$;

CREATE FUNCTION media.bound_delivery_photo_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT p_country='IN' AND media.delivery_photo_storage_namespace_ready(p_tenant,p_country,p_namespace,p_descriptor)
        AND media.unused_delivery_photo_tombstone_ready()
        AND EXISTS(SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=p_namespace AND enabled)
        AND (SELECT count(*)=8 FROM pg_trigger WHERE tgenabled='A' AND tgfoid='media.protect_bound_delivery_photo_erasure_history()'::regprocedure
            AND tgname IN('bound_photo_erasure_immutable','bound_photo_erasure_no_truncate') AND tgrelid IN('media.bound_delivery_photo_erasure_namespaces'::regclass,
                'media.bound_delivery_photo_erasure_requests'::regclass,'media.bound_delivery_photo_erasure_approvals'::regclass,'media.bound_delivery_photo_erasure_jobs'::regclass));
$$;
CREATE FUNCTION media.bound_delivery_photo_erasure_ready(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_journal uuid,p_journal_descriptor text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.bound_delivery_photo_erasure_ready(p_tenant,p_country,p_namespace,p_descriptor) AND EXISTS(
        SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces WHERE namespace_id=p_namespace AND journal_namespace_id=p_journal AND journal_descriptor_sha256=p_journal_descriptor AND enabled);
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text),media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text) TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_ready(uuid,text,uuid,text,uuid,text) TO planext4u_media_bound_photo_erasure_runtime;

-- The caller first locks policy and every source owner. This helper then holds
-- the exact current tombstone, immutable two-object provenance and upload/job.
CREATE FUNCTION media.lock_bound_delivery_photo_snapshot(p_tenant uuid,p_country text,p_rider uuid,p_task uuid,p_order uuid,p_customer uuid,p_used uuid,p_asset uuid,p_reservation text,p_namespace uuid)
RETURNS TABLE(asset media.assets,origin media.delivery_photo_uploads,tombstone media.unused_delivery_photo_tombstones,processing media.processing_jobs)
LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; t media.unused_delivery_photo_tombstones%ROWTYPE; u media.upload_sessions%ROWTYPE; j media.processing_jobs%ROWTYPE;
BEGIN
    SELECT * INTO a FROM media.assets WHERE id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=p_rider::text AND resource_id=p_task::text FOR UPDATE NOWAIT;
    IF NOT FOUND OR a.purpose<>'DELIVERY_PHOTO' OR a.classification<>'CONFIDENTIAL' OR a.status<>'DELETED' OR a.lifecycle_state<>'DELETED' OR a.version<>4
        OR a.rejected_code IS NOT NULL OR a.private_processing_version IS DISTINCT FROM 'private-v1' OR a.visual_processing_version IS NOT NULL THEN RETURN; END IF;
    SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=p_asset AND namespace_id=p_namespace AND tenant_id=p_tenant AND country=p_country AND rider_id=p_rider AND task_id=p_task FOR SHARE NOWAIT;
    IF NOT FOUND OR b.closed_at IS NOT NULL OR b.original_version_id IS NULL OR b.derived_version_id IS NULL OR b.sealed_at IS NULL
        OR (a.created_at,a.upload_expires_at,a.ready_at,a.processed_at,a.processing_source_sha256,a.checksum_sha256,a.content_type,a.size_bytes,a.object_key)
            IS DISTINCT FROM (b.grant_created_at,b.grant_expires_at,b.sealed_at,b.sealed_at,b.grant_checksum_sha256,b.derived_checksum_sha256,b.derived_content_type,b.derived_size_bytes,b.original_key||'/private-v1/'||b.grant_checksum_sha256) THEN RETURN; END IF;
    SELECT * INTO t FROM media.unused_delivery_photo_tombstones WHERE asset_id=p_asset AND change_id=p_reservation AND tenant_id=p_tenant AND country=p_country
        AND rider_id=p_rider AND task_id=p_task AND order_id=p_order AND customer_id=p_customer AND used_photo_id=p_used AND retained_revision=3 FOR SHARE NOWAIT;
    IF NOT FOUND OR a.updated_at<>t.reserved_at THEN RETURN; END IF;
    SELECT * INTO u FROM media.upload_sessions WHERE id=p_asset AND asset_id=p_asset AND created_at=b.grant_created_at AND expires_at=b.grant_expires_at AND completed_at=b.sealed_at FOR SHARE NOWAIT;
    IF NOT FOUND OR EXISTS(SELECT 1 FROM media.upload_sessions WHERE asset_id=p_asset AND id<>p_asset) THEN RETURN; END IF;
    SELECT * INTO j FROM media.processing_jobs WHERE asset_id=p_asset AND tenant_id=p_tenant AND country=p_country AND owner_id=p_rider::text
        AND attempts>0 AND completed_at>=b.sealed_at AND isfinite(completed_at) AND lease_token IS NULL AND lease_until IS NULL FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    RETURN QUERY SELECT a,b,t,j;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN;
END $$;
REVOKE ALL ON FUNCTION media.lock_bound_delivery_photo_snapshot(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,text,uuid) FROM PUBLIC;

CREATE FUNCTION media.bound_delivery_photo_retention_days(p_request media.bound_delivery_photo_erasure_requests,p_approval media.bound_delivery_photo_erasure_approvals)
RETURNS integer LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE days integer;
BEGIN
    IF admin.bound_delivery_photo_erasure_approved(p_request.tenant_id,p_request.country,p_request.rider_id,p_approval.change_id,p_approval.policy_revision,p_approval.evidence_id,
        p_request.namespace_id,p_request.descriptor_sha256,p_request.task_id,p_request.order_id,p_request.customer_id,p_request.used_photo_id,p_request.asset_id,p_request.reservation_change_id) IS NOT TRUE THEN RETURN NULL; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_request.tenant_id,p_request.country,p_request.rider_id::text,p_approval.policy_revision,p_approval.evidence_id,p_approval.catalog_fingerprint,'media.private_assets');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500 OR identity.scoped_account_erasure_subject_effective(p_request.tenant_id,p_request.rider_id::text) IS NOT TRUE THEN RETURN NULL; END IF;
    RETURN days;
END $$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_retention_days(media.bound_delivery_photo_erasure_requests,media.bound_delivery_photo_erasure_approvals) FROM PUBLIC;

CREATE FUNCTION media.enqueue_bound_delivery_photo_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text,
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

CREATE FUNCTION media.claim_bound_delivery_photo_erasure(p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_token uuid,p_drain integer)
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

CREATE FUNCTION media.authorize_bound_delivery_photo_erasure_job(p_asset uuid,p_token uuid,p_drain integer)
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

CREATE FUNCTION media.finish_bound_delivery_photo_erasure(p_asset uuid,p_token uuid,p_drain integer,p_result text,p_approval text,p_attempt text,p_pending text,p_verified text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE authorized record;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR (p_drain BETWEEN 1 AND 86400 AND p_result IN('VERIFIED','BLOCKED','RETRY')) IS NOT TRUE THEN RETURN false; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF p_result='VERIFIED' THEN
        IF (p_approval ~ '^change-[a-f0-9]{64}$' AND p_attempt ~ '^[a-f0-9]{64}$' AND p_pending ~ '^[a-f0-9]{64}$' AND p_verified ~ '^[a-f0-9]{64}$'
            AND p_pending<>p_verified AND p_attempt NOT IN(p_pending,p_verified)) IS NOT TRUE THEN RETURN false; END IF;
        SELECT a.authority_change_id,a.attempt_sha256 INTO authorized FROM media.authorize_bound_delivery_photo_erasure_job(p_asset,p_token,p_drain) a;
        IF NOT FOUND OR authorized.authority_change_id IS DISTINCT FROM p_approval OR authorized.attempt_sha256 IS DISTINCT FROM p_attempt THEN RETURN false; END IF;
    ELSIF p_approval IS NOT NULL OR p_attempt IS NOT NULL OR p_pending IS NOT NULL OR p_verified IS NOT NULL THEN RETURN false; END IF;
    UPDATE media.bound_delivery_photo_erasure_jobs j SET lease_token=NULL,leased_at=NULL,lease_until=NULL,lease_drain_seconds=NULL,last_status=p_result,
        completed_at=CASE WHEN p_result='VERIFIED' THEN clock_timestamp() ELSE NULL END,verified_under_change_id=p_approval,verified_attempt_sha256=p_attempt,
        pending_journal_receipt_sha256=p_pending,verified_journal_receipt_sha256=p_verified,
        next_attempt_at=clock_timestamp()+make_interval(secs=>CASE WHEN p_result='BLOCKED' THEN 300 ELSE power(2,least(j.attempts,8))::integer END)
    WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.lease_drain_seconds=p_drain AND j.completed_at IS NULL AND j.lease_until>clock_timestamp();
    RETURN FOUND;
END $$;
REVOKE ALL ON FUNCTION media.finish_bound_delivery_photo_erasure(uuid,uuid,integer,text,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.finish_bound_delivery_photo_erasure(uuid,uuid,integer,text,text,text,text,text) TO planext4u_media_bound_photo_erasure_runtime;
GRANT USAGE ON SCHEMA media TO planext4u_media_bound_photo_erasure_runtime;

CREATE FUNCTION media.bound_delivery_photo_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE WHEN j.completed_at IS NOT NULL THEN 'VERIFIED' WHEN j.lease_until>clock_timestamp() THEN 'RUNNING' ELSE j.last_status END
    FROM media.bound_delivery_photo_erasure_approvals ap JOIN media.bound_delivery_photo_erasure_requests r ON r.change_id=ap.request_id
    JOIN media.bound_delivery_photo_erasure_jobs j ON j.request_id=r.change_id WHERE p_country='IN' AND ap.change_id=p_change AND r.tenant_id=p_tenant AND r.country=p_country;
$$;
REVOKE ALL ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.bound_delivery_photo_erasure_status(uuid,text,text) TO planext4u_admin_runtime;
RESET ROLE;
