SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));

CREATE TABLE media.unused_delivery_signature_erasure_requests (
    change_id text PRIMARY KEY CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    rider_id uuid NOT NULL,
    queued_at timestamptz NOT NULL,
    asset_count integer NOT NULL CHECK (asset_count BETWEEN 1 AND 32)
);
CREATE INDEX unused_delivery_signature_erasure_scope_idx
    ON media.unused_delivery_signature_erasure_requests(tenant_id,country,rider_id);

CREATE TABLE media.unused_delivery_signature_erasure_approvals (
    change_id text PRIMARY KEY CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    request_id text NOT NULL REFERENCES media.unused_delivery_signature_erasure_requests(change_id),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_fingerprint text NOT NULL CHECK (catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    UNIQUE (request_id,policy_revision),
    UNIQUE (request_id,change_id)
);

CREATE TABLE media.unused_delivery_signature_erasure_jobs (
    asset_id uuid PRIMARY KEY REFERENCES media.assets(id),
    request_id text NOT NULL REFERENCES media.unused_delivery_signature_erasure_requests(change_id),
    task_id uuid NOT NULL,
    last_retained_at timestamptz NOT NULL,
    upload_expires_at timestamptz NOT NULL,
    next_attempt_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    lease_token uuid,
    lease_until timestamptz,
    last_status text NOT NULL DEFAULT 'QUEUED' CHECK (last_status IN ('QUEUED','RETRY','BLOCKED','VERIFIED')),
    completed_at timestamptz,
    verified_under_change_id text,
    FOREIGN KEY (request_id,verified_under_change_id) REFERENCES media.unused_delivery_signature_erasure_approvals(request_id,change_id),
    CHECK ((lease_token IS NULL)=(lease_until IS NULL)),
    CHECK ((completed_at IS NOT NULL)=(last_status='VERIFIED')),
    CHECK ((completed_at IS NOT NULL)=(verified_under_change_id IS NOT NULL)),
    CHECK (completed_at IS NULL OR lease_token IS NULL)
);
CREATE INDEX unused_delivery_signature_erasure_due_idx
    ON media.unused_delivery_signature_erasure_jobs(next_attempt_at,asset_id) WHERE completed_at IS NULL;
CREATE INDEX unused_delivery_signature_erasure_request_idx
    ON media.unused_delivery_signature_erasure_jobs(request_id);
CREATE INDEX unused_delivery_signature_erasure_candidates_idx
    ON media.assets(tenant_id,country,owner_id,id)
    WHERE purpose='DELIVERY_SIGNATURE' AND classification='CONFIDENTIAL' AND lifecycle_state='READY' AND version=3;

REVOKE ALL ON media.unused_delivery_signature_erasure_requests,media.unused_delivery_signature_erasure_approvals,
    media.unused_delivery_signature_erasure_jobs FROM PUBLIC;

CREATE FUNCTION media.protect_unused_delivery_signature_erasure_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP<>'UPDATE' OR TG_TABLE_NAME<>'unused_delivery_signature_erasure_jobs' THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature erasure history is immutable';
    END IF;
    IF OLD.completed_at IS NOT NULL OR
        (OLD.asset_id,OLD.request_id,OLD.task_id,OLD.last_retained_at,OLD.upload_expires_at)
        IS DISTINCT FROM (NEW.asset_id,NEW.request_id,NEW.task_id,NEW.last_retained_at,NEW.upload_expires_at) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature erasure receipt is immutable';
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.protect_unused_delivery_signature_erasure_history() FROM PUBLIC;
DO $$
DECLARE relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY['unused_delivery_signature_erasure_requests',
        'unused_delivery_signature_erasure_approvals','unused_delivery_signature_erasure_jobs'] LOOP
        EXECUTE format('CREATE TRIGGER signature_erasure_history BEFORE UPDATE OR DELETE ON media.%I
            FOR EACH ROW EXECUTE FUNCTION media.protect_unused_delivery_signature_erasure_history()',relation);
        EXECUTE format('CREATE TRIGGER signature_erasure_no_truncate BEFORE TRUNCATE ON media.%I
            FOR EACH STATEMENT EXECUTE FUNCTION media.protect_unused_delivery_signature_erasure_history()',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER signature_erasure_history',relation);
        EXECUTE format('ALTER TABLE media.%I ENABLE ALWAYS TRIGGER signature_erasure_no_truncate',relation);
    END LOOP;
END $$;

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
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

CREATE FUNCTION media.protect_unused_delivery_signature_erasure_upload()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid;
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    PERFORM 1 FROM media.assets a WHERE a.id=target AND a.purpose='DELIVERY_SIGNATURE' FOR SHARE NOWAIT;
    IF FOUND AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j WHERE j.asset_id=target) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature erasure upload evidence is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN
    RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature upload authority is unavailable';
END $$;
REVOKE ALL ON FUNCTION media.protect_unused_delivery_signature_erasure_upload() FROM PUBLIC;
CREATE TRIGGER protect_unused_delivery_signature_erasure_upload BEFORE INSERT OR UPDATE OR DELETE ON media.upload_sessions
    FOR EACH ROW EXECUTE FUNCTION media.protect_unused_delivery_signature_erasure_upload();
ALTER TABLE media.upload_sessions ENABLE ALWAYS TRIGGER protect_unused_delivery_signature_erasure_upload;

CREATE FUNCTION media.unused_delivery_signature_retention_days(
    p_tenant uuid,p_country text,p_rider uuid,p_change text,p_revision bigint,p_evidence uuid,p_catalog text
) RETURNS integer LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
DECLARE days integer;
BEGIN
    IF admin.unused_delivery_signature_erasure_approved(p_tenant,p_country,p_rider::text,p_change,p_revision,p_evidence)
        IS DISTINCT FROM true THEN RETURN NULL; END IF;
    days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_rider::text,
        p_revision,p_evidence,p_catalog,'media.private_assets');
    IF days IS NULL OR days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_rider::text) IS DISTINCT FROM true THEN
        RETURN NULL;
    END IF;
    RETURN days;
EXCEPTION WHEN invalid_schema_name OR undefined_function OR insufficient_privilege THEN RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION media.unused_delivery_signature_retention_days(uuid,text,uuid,text,bigint,uuid,text) FROM PUBLIC;

CREATE FUNCTION media.enqueue_unused_delivery_signature_erasure(
    p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    rider uuid;
    days integer;
    observed timestamptz;
    cutoff timestamptz;
    reference_at timestamptz;
    candidate record;
    candidates uuid[];
    eligible uuid[]:=ARRAY[]::uuid[];
    retained_at timestamptz[]:=ARRAY[]::timestamptz[];
    pending text[];
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR
        (p_tenant IS NOT NULL AND p_country IN ('IN','NG') AND p_subject ~
         '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
         AND p_change ~ '^change-[0-9a-f]{64}$' AND p_revision>0 AND p_evidence IS NOT NULL
         AND p_catalog ~ '^[0-9a-f]{64}$') IS NOT TRUE THEN RETURN 'BLOCKED'; END IF;
    rider:=p_subject::uuid;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF NOT media.unused_delivery_signature_erasure_ready() THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||p_tenant::text,0));
    days:=media.unused_delivery_signature_retention_days(p_tenant,p_country,rider,p_change,p_revision,p_evidence,p_catalog);
    IF days IS NULL THEN RETURN 'BLOCKED'; END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('media-unused-signature-scope:'||p_tenant::text||':'||p_country||':'||p_subject,0));
    IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a WHERE a.change_id=p_change) THEN
        IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a
            JOIN media.unused_delivery_signature_erasure_requests r ON r.change_id=a.request_id
            WHERE a.change_id=p_change AND a.policy_revision=p_revision AND a.evidence_id=p_evidence
              AND a.catalog_fingerprint=p_catalog AND r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider) THEN
            RETURN 'QUEUED';
        END IF;
        RETURN 'BLOCKED';
    END IF;
    observed:=clock_timestamp();
    cutoff:=observed-days*interval '24 hours';
    SELECT ARRAY(SELECT r.change_id FROM media.unused_delivery_signature_erasure_requests r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.rider_id=rider
          AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
              WHERE j.request_id=r.change_id AND j.completed_at IS NULL) LIMIT 2) INTO pending;
    IF cardinality(pending)>1 THEN RETURN 'BLOCKED'; END IF;
    IF cardinality(pending)=1 THEN
        IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_approvals a
                   WHERE a.request_id=pending[1] AND a.policy_revision>=p_revision)
            OR EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
                WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND j.last_retained_at>cutoff) THEN
            RETURN 'BLOCKED';
        END IF;
        INSERT INTO media.unused_delivery_signature_erasure_approvals
            VALUES(p_change,pending[1],p_revision,p_evidence,p_catalog);
        UPDATE media.unused_delivery_signature_erasure_jobs j SET last_status='QUEUED',
            next_attempt_at=greatest(observed,j.upload_expires_at)
        WHERE j.request_id=pending[1] AND j.completed_at IS NULL AND (j.lease_until IS NULL OR j.lease_until<=observed);
        RETURN 'QUEUED';
    END IF;
    SELECT ARRAY(SELECT a.id FROM media.assets a WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.owner_id=p_subject
        AND a.purpose='DELIVERY_SIGNATURE' AND a.classification='CONFIDENTIAL' AND a.lifecycle_state='READY' AND a.version=3
        ORDER BY a.id LIMIT 33) INTO candidates;
    IF cardinality(candidates) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    FOR candidate IN SELECT a.id,a.resource_id FROM media.assets a WHERE a.id=ANY(candidates) ORDER BY a.id LOOP
        IF candidate.resource_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN CONTINUE; END IF;
        reference_at:=media.lock_unused_ready_delivery_signature(candidate.id,p_tenant,p_country,rider,candidate.resource_id::uuid);
        IF reference_at<=cutoff THEN
            eligible:=array_append(eligible,candidate.id);
            retained_at:=array_append(retained_at,reference_at);
        END IF;
    END LOOP;
    IF cardinality(eligible)=0 THEN RETURN 'BLOCKED'; END IF;
    INSERT INTO media.unused_delivery_signature_erasure_requests VALUES(p_change,p_tenant,p_country,rider,observed,cardinality(eligible));
    INSERT INTO media.unused_delivery_signature_erasure_approvals VALUES(p_change,p_change,p_revision,p_evidence,p_catalog);
    INSERT INTO media.unused_delivery_signature_erasure_jobs(asset_id,request_id,task_id,last_retained_at,upload_expires_at,next_attempt_at)
        SELECT a.id,p_change,a.resource_id::uuid,e.last_retained,a.upload_expires_at,observed
        FROM unnest(eligible,retained_at) AS e(asset_id,last_retained) JOIN media.assets a ON a.id=e.asset_id;
    UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=4,updated_at=observed
        WHERE a.id=ANY(eligible);
    RETURN 'QUEUED';
EXCEPTION WHEN lock_not_available OR serialization_failure OR SQLSTATE 'P4M01' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_unused_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_unused_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.unused_delivery_signature_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE
        WHEN count(*) FILTER (WHERE j.completed_at IS NOT NULL)=r.asset_count THEN 'VERIFIED'
        WHEN bool_or(j.lease_until>clock_timestamp()) THEN 'RUNNING'
        WHEN bool_or(j.last_status='BLOCKED') THEN 'BLOCKED'
        WHEN bool_or(j.last_status='RETRY') THEN 'RETRY'
        ELSE 'QUEUED'
    END
    FROM media.unused_delivery_signature_erasure_approvals a
    JOIN media.unused_delivery_signature_erasure_requests r ON r.change_id=a.request_id
    JOIN media.unused_delivery_signature_erasure_jobs j ON j.request_id=r.change_id
    WHERE r.tenant_id=p_tenant AND r.country=p_country AND a.change_id=p_change
    GROUP BY r.asset_count;
$$;
REVOKE ALL ON FUNCTION media.unused_delivery_signature_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.unused_delivery_signature_erasure_status(uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.claim_unused_delivery_signature_erasure(p_token uuid,p_drain_seconds integer)
RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE claimed uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_token IS NULL
        OR (p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN NULL; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    WITH due AS (
        SELECT j.asset_id FROM media.unused_delivery_signature_erasure_jobs j
        WHERE j.completed_at IS NULL AND j.next_attempt_at<=clock_timestamp()
          AND j.upload_expires_at+make_interval(secs=>p_drain_seconds)<=clock_timestamp()
          AND (j.lease_until IS NULL OR j.lease_until<=clock_timestamp())
        ORDER BY j.next_attempt_at,j.asset_id LIMIT 1 FOR UPDATE SKIP LOCKED
    )
    UPDATE media.unused_delivery_signature_erasure_jobs j SET lease_token=p_token,
        lease_until=clock_timestamp()+interval '60 seconds',attempts=least(j.attempts,1000000)+1
    FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id INTO claimed;
    RETURN claimed;
END $$;

CREATE FUNCTION media.authorize_unused_delivery_signature_erasure_job(p_asset uuid,p_token uuid,p_drain_seconds integer)
RETURNS TABLE(tenant_id uuid,country text,owner_id text,asset_version bigint,cutoff timestamptz,authority_change_id text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    req media.unused_delivery_signature_erasure_requests%ROWTYPE;
    job media.unused_delivery_signature_erasure_jobs%ROWTYPE;
    approval media.unused_delivery_signature_erasure_approvals%ROWTYPE;
    days integer;
    closed_at timestamptz;
    observed timestamptz;
    cutoff_at timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR (p_drain_seconds BETWEEN 1 AND 86400) IS NOT TRUE THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF NOT media.unused_delivery_signature_erasure_ready() THEN RETURN; END IF;
    SELECT j.* INTO job FROM media.unused_delivery_signature_erasure_jobs j
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL;
    IF NOT FOUND THEN RETURN; END IF;
    SELECT r.* INTO STRICT req FROM media.unused_delivery_signature_erasure_requests r WHERE r.change_id=job.request_id;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||req.tenant_id::text,0));
    SELECT a.* INTO approval FROM media.unused_delivery_signature_erasure_approvals a
        WHERE a.request_id=req.change_id ORDER BY a.policy_revision DESC LIMIT 1;
    IF NOT FOUND THEN RETURN; END IF;
    days:=media.unused_delivery_signature_retention_days(req.tenant_id,req.country,req.rider_id,approval.change_id,
        approval.policy_revision,approval.evidence_id,approval.catalog_fingerprint);
    IF days IS NULL THEN RETURN; END IF;
    closed_at:=media.lock_delivery_signature_reference_proof(p_asset,req.tenant_id,req.country,req.rider_id,job.task_id);
    IF closed_at IS NULL THEN RETURN; END IF;
    observed:=clock_timestamp();
    cutoff_at:=observed-days*interval '24 hours';
    IF greatest(closed_at,job.last_retained_at)>cutoff_at
        OR job.upload_expires_at+make_interval(secs=>p_drain_seconds)>observed THEN RETURN; END IF;
    PERFORM 1 FROM media.assets a WHERE a.id=p_asset AND a.tenant_id=req.tenant_id AND a.country=req.country
        AND a.owner_id=req.rider_id::text AND a.resource_id=job.task_id::text AND a.purpose='DELIVERY_SIGNATURE'
        AND a.classification='CONFIDENTIAL' AND a.status='DELETED' AND a.lifecycle_state='DELETED' AND a.version=4
        AND a.object_key='tenants/'||req.tenant_id::text||'/owners/'||req.rider_id::text||'/media/'||a.id::text
        AND a.upload_expires_at=job.upload_expires_at AND a.updated_at=req.queued_at
        AND isfinite(a.ready_at) AND a.ready_at>=a.created_at AND a.ready_at<=job.last_retained_at
        AND a.content_type='image/png' AND a.size_bytes<=1048576 AND a.rejected_code IS NULL
        AND a.processed_at IS NULL AND a.visual_processing_version IS NULL AND a.private_processing_version IS NULL
        AND a.processing_source_sha256 IS NULL
        AND EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id=a.id
                    AND u.expires_at=a.upload_expires_at AND u.completed_at=a.ready_at AND u.created_at=a.created_at)
        AND NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        AND NOT EXISTS (SELECT 1 FROM media.processing_jobs pj WHERE pj.asset_id=a.id)
        FOR UPDATE NOWAIT;
    IF NOT FOUND THEN RETURN; END IF;
    RETURN QUERY SELECT req.tenant_id,req.country,req.rider_id::text,4::bigint,cutoff_at,approval.change_id
        FROM media.unused_delivery_signature_erasure_jobs j
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL
          AND j.lease_until>clock_timestamp()+interval '15 seconds' FOR UPDATE NOWAIT;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN;
END $$;

CREATE FUNCTION media.finish_unused_delivery_signature_erasure(p_asset uuid,p_token uuid,p_drain_seconds integer,p_result text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE approved_change text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR (p_drain_seconds BETWEEN 1 AND 86400 AND p_result IN ('VERIFIED','BLOCKED','RETRY')) IS NOT TRUE THEN RETURN false; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-delivery-signature-schema',0));
    IF p_result='VERIFIED' THEN
        SELECT a.authority_change_id INTO approved_change
            FROM media.authorize_unused_delivery_signature_erasure_job(p_asset,p_token,p_drain_seconds) a;
        IF NOT FOUND THEN RETURN false; END IF;
    END IF;
    UPDATE media.unused_delivery_signature_erasure_jobs j SET lease_token=NULL,lease_until=NULL,last_status=p_result,
        completed_at=CASE WHEN p_result='VERIFIED' THEN clock_timestamp() ELSE NULL END,
        verified_under_change_id=approved_change,
        next_attempt_at=clock_timestamp()+make_interval(secs=>CASE WHEN p_result='BLOCKED' THEN 300 ELSE power(2,least(j.attempts,8))::integer END)
    WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL AND j.lease_until>clock_timestamp();
    RETURN FOUND;
END $$;

CREATE FUNCTION media.unused_delivery_signature_erasure_ready()
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF NOT COALESCE(has_table_privilege(current_user,to_regclass('fulfillment.private_delivery_signature_write_fence_installed'),'SELECT'),false)
      OR NOT COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.private_delivery_signature_unused_after(uuid,text,uuid,uuid,uuid)'),'EXECUTE'),false)
      OR NOT COALESCE(has_function_privilege(current_user,to_regprocedure('admin.unused_delivery_signature_erasure_approved(uuid,text,text,text,bigint,uuid)'),'EXECUTE'),false) THEN
        RETURN false;
    END IF;
    RETURN EXISTS (SELECT 1 FROM media.private_delivery_signature_reference_guard_installed WHERE installed IS TRUE)
      AND EXISTS (SELECT 1 FROM fulfillment.private_delivery_signature_write_fence_installed WHERE installed IS TRUE)
      AND EXISTS (SELECT 1 FROM pg_catalog.pg_trigger t WHERE t.tgrelid='media.upload_sessions'::regclass
                  AND t.tgname='protect_unused_delivery_signature_erasure_upload' AND t.tgenabled='A');
EXCEPTION WHEN invalid_schema_name OR undefined_table OR undefined_function OR insufficient_privilege THEN RETURN false;
END
$$;
REVOKE ALL ON FUNCTION media.claim_unused_delivery_signature_erasure(uuid,integer),
    media.authorize_unused_delivery_signature_erasure_job(uuid,uuid,integer),
    media.finish_unused_delivery_signature_erasure(uuid,uuid,integer,text),
    media.unused_delivery_signature_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_unused_delivery_signature_erasure(uuid,integer),
    media.authorize_unused_delivery_signature_erasure_job(uuid,uuid,integer),
    media.finish_unused_delivery_signature_erasure(uuid,uuid,integer,text),
    media.unused_delivery_signature_erasure_ready() TO planext4u_media_runtime;

RESET ROLE;
