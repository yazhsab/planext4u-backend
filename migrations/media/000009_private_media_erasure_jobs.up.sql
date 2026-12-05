SET ROLE planext4u_media_owner;

CREATE TABLE media.private_media_erasure_requests (
    change_id text PRIMARY KEY CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country IN ('IN','NG')),
    owner_id text NOT NULL CHECK (owner_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_fingerprint text NOT NULL CHECK (catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    asset_count integer NOT NULL CHECK (asset_count BETWEEN 1 AND 32),
    queued_at timestamptz NOT NULL,
    UNIQUE (tenant_id,country,owner_id)
);

CREATE TABLE media.private_media_erasure_reapprovals (
    change_id text PRIMARY KEY CHECK (change_id ~ '^change-[a-f0-9]{64}$'),
    original_change_id text NOT NULL REFERENCES media.private_media_erasure_requests(change_id),
    policy_revision bigint NOT NULL CHECK (policy_revision>0),
    evidence_id uuid NOT NULL,
    catalog_fingerprint text NOT NULL CHECK (catalog_fingerprint ~ '^[a-f0-9]{64}$'),
    approved_at timestamptz NOT NULL,
    UNIQUE (original_change_id,policy_revision)
);

CREATE TABLE media.private_media_erasure_jobs (
    asset_id uuid PRIMARY KEY REFERENCES media.assets(id),
    change_id text NOT NULL REFERENCES media.private_media_erasure_requests(change_id),
    asset_version bigint NOT NULL CHECK (asset_version=2),
    last_asset_update timestamptz NOT NULL,
    upload_expires_at timestamptz NOT NULL,
    next_attempt_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    lease_token uuid,
    lease_until timestamptz,
    last_status text NOT NULL DEFAULT 'QUEUED' CHECK (last_status IN ('QUEUED','RETRY','BLOCKED','VERIFIED')),
    completed_at timestamptz,
    verified_under_change_id text CHECK (verified_under_change_id ~ '^change-[a-f0-9]{64}$'),
    CHECK ((lease_token IS NULL)=(lease_until IS NULL)),
    CHECK ((completed_at IS NOT NULL)=(last_status='VERIFIED')),
    CHECK ((completed_at IS NOT NULL)=(verified_under_change_id IS NOT NULL)),
    CHECK (completed_at IS NULL OR lease_token IS NULL)
);
CREATE INDEX private_media_erasure_jobs_due_idx
    ON media.private_media_erasure_jobs(next_attempt_at,asset_id) WHERE completed_at IS NULL;
CREATE INDEX private_media_erasure_candidates_idx
    ON media.assets(tenant_id,country,owner_id,id)
    WHERE classification='RESTRICTED' AND purpose='IDENTITY_DOCUMENT' AND lifecycle_state='PENDING_UPLOAD' AND version=1;
CREATE INDEX private_media_erasure_upload_session_idx ON media.upload_sessions(asset_id,id);
REVOKE ALL ON media.private_media_erasure_requests,media.private_media_erasure_reapprovals,media.private_media_erasure_jobs FROM PUBLIC;

CREATE FUNCTION media.protect_private_media_erasure_history() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP<>'UPDATE' OR TG_TABLE_NAME<>'private_media_erasure_jobs' THEN
        RAISE EXCEPTION 'media erasure history is immutable';
    END IF;
    IF OLD.completed_at IS NOT NULL OR
        (OLD.asset_id,OLD.change_id,OLD.asset_version,OLD.last_asset_update,OLD.upload_expires_at)
        IS DISTINCT FROM (NEW.asset_id,NEW.change_id,NEW.asset_version,NEW.last_asset_update,NEW.upload_expires_at) THEN
        RAISE EXCEPTION 'media erasure receipt is immutable';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER private_media_erasure_request_immutable BEFORE UPDATE OR DELETE ON media.private_media_erasure_requests
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_history();
CREATE TRIGGER private_media_erasure_request_no_truncate BEFORE TRUNCATE ON media.private_media_erasure_requests
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_private_media_erasure_history();
CREATE TRIGGER private_media_erasure_reapproval_immutable BEFORE UPDATE OR DELETE ON media.private_media_erasure_reapprovals
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_history();
CREATE TRIGGER private_media_erasure_reapproval_no_truncate BEFORE TRUNCATE ON media.private_media_erasure_reapprovals
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_private_media_erasure_history();
CREATE TRIGGER private_media_erasure_job_immutable BEFORE UPDATE OR DELETE ON media.private_media_erasure_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_history();
CREATE TRIGGER private_media_erasure_job_no_truncate BEFORE TRUNCATE ON media.private_media_erasure_jobs
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_private_media_erasure_history();

CREATE FUNCTION media.protect_private_media_erasure_asset() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        IF NEW.purpose='IDENTITY_DOCUMENT' THEN
            IF current_setting('transaction_isolation')<>'read committed' THEN
                RAISE SQLSTATE 'P4M01' USING MESSAGE='private media grant requires current authority';
            END IF;
            PERFORM pg_advisory_xact_lock(hashtextextended('media-private-erasure:'||NEW.tenant_id::text||':'||NEW.country||':'||NEW.owner_id,0));
            IF EXISTS (SELECT 1 FROM media.private_media_erasure_requests r
                       WHERE r.tenant_id=NEW.tenant_id AND r.country=NEW.country AND r.owner_id=NEW.owner_id) THEN
                RAISE SQLSTATE 'P4M01' USING MESSAGE='private media grant is unavailable';
            END IF;
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.purpose='IDENTITY_DOCUMENT' AND current_setting('transaction_isolation')<>'read committed' THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media update requires current authority';
    END IF;
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j WHERE j.asset_id=OLD.id) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media tombstone is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF (OLD.purpose='IDENTITY_DOCUMENT' OR NEW.purpose='IDENTITY_DOCUMENT') AND
        (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_id,OLD.purpose) IS DISTINCT FROM
        (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_id,NEW.purpose) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media scope is immutable';
    END IF;
    IF OLD.purpose='IDENTITY_DOCUMENT' AND (NEW.version<OLD.version
        OR (NEW.lifecycle_state='PENDING_UPLOAD' AND OLD.lifecycle_state<>'PENDING_UPLOAD')) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media upload state cannot be restored';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER protect_private_media_erasure_asset BEFORE INSERT OR UPDATE OR DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_asset();

-- Lock in the same order as the existing writers, which lock the asset before
-- they insert/update its upload session or legacy cleanup job.
CREATE FUNCTION media.protect_private_media_erasure_children() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid;
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    IF TG_OP='UPDATE' AND OLD.asset_id<>NEW.asset_id THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media child scope is immutable';
    END IF;
    -- Existing legacy jobs already make a row ineligible. Their claim path
    -- locks the job first, so only new children need the asset lock here.
    IF TG_OP='INSERT' THEN
        PERFORM 1 FROM media.assets a WHERE a.id=target FOR UPDATE;
    END IF;
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j WHERE j.asset_id=target) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='private media is reserved for version erasure';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER protect_private_media_erasure_upload BEFORE INSERT OR UPDATE OR DELETE ON media.upload_sessions
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_children();
CREATE TRIGGER protect_private_media_erasure_processing BEFORE INSERT OR UPDATE OR DELETE ON media.processing_jobs
    FOR EACH ROW EXECUTE FUNCTION media.protect_private_media_erasure_children();

CREATE FUNCTION media.enqueue_private_media_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    retained_days integer;
    cutoff timestamptz;
    queued timestamptz;
    asset_ids uuid[];
    original_change text;
    original_revision bigint;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL
        OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_subject IS NULL
        OR p_subject !~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$' OR position('..' in p_subject)>0
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR p_revision IS NULL OR p_revision<=0 OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN
        RETURN 'BLOCKED';
    END IF;
    IF admin.scoped_account_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,'ERASE_PRIVATE_MEDIA_VERSIONS') IS DISTINCT FROM true THEN
        RETURN 'BLOCKED';
    END IF;
    retained_days:=configuration.scoped_account_erasure_retention_days(p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,'media.private_assets');
    IF retained_days IS NULL OR retained_days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(p_tenant,p_subject) IS DISTINCT FROM true THEN
        RETURN 'BLOCKED';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('media-private-erasure:'||p_tenant::text||':'||p_country||':'||p_subject,0));
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_requests r WHERE r.change_id=p_change AND r.tenant_id=p_tenant
        AND r.country=p_country AND r.owner_id=p_subject AND r.policy_revision=p_revision AND r.evidence_id=p_evidence
        AND r.catalog_fingerprint=p_catalog) THEN
        RETURN 'QUEUED';
    END IF;
    queued:=clock_timestamp();
    cutoff:=queued-retained_days*interval '24 hours';
    SELECT r.change_id,r.policy_revision INTO original_change,original_revision
        FROM media.private_media_erasure_requests r WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.owner_id=p_subject;
    IF FOUND THEN
        IF EXISTS (SELECT 1 FROM media.private_media_erasure_reapprovals q WHERE q.original_change_id=original_change
            AND q.change_id=p_change AND q.policy_revision=p_revision AND q.evidence_id=p_evidence AND q.catalog_fingerprint=p_catalog) THEN
            RETURN 'QUEUED';
        END IF;
        -- A later approved revision can resume the same incomplete job set.
        -- It cannot add a key, replace the original request or change a completed receipt.
        IF p_revision<=original_revision
            OR EXISTS (SELECT 1 FROM media.private_media_erasure_reapprovals q
                WHERE q.original_change_id=original_change AND q.policy_revision>=p_revision)
            OR NOT EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j
                WHERE j.change_id=original_change AND j.completed_at IS NULL)
            OR EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j
                WHERE j.change_id=original_change AND j.completed_at IS NULL AND j.last_asset_update>cutoff) THEN
            RETURN 'BLOCKED';
        END IF;
        INSERT INTO media.private_media_erasure_reapprovals(change_id,original_change_id,policy_revision,evidence_id,catalog_fingerprint,approved_at)
            VALUES(p_change,original_change,p_revision,p_evidence,p_catalog,queued);
        UPDATE media.private_media_erasure_jobs j SET next_attempt_at=greatest(queued,j.upload_expires_at),last_status='QUEUED'
            WHERE j.change_id=original_change AND j.completed_at IS NULL AND (j.lease_until IS NULL OR j.lease_until<=queued);
        RETURN 'QUEUED';
    END IF;
    SELECT ARRAY(SELECT a.id FROM media.assets a WHERE a.tenant_id=p_tenant AND a.country=p_country
        AND a.owner_id=p_subject AND a.classification='RESTRICTED' AND a.purpose='IDENTITY_DOCUMENT'
        AND a.lifecycle_state='PENDING_UPLOAD' AND a.version=1 ORDER BY a.id LIMIT 33 FOR UPDATE) INTO asset_ids;
    IF cardinality(asset_ids) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    -- Only never-ready, unprocessed initial upload rows can prove that no
    -- other owner could have accepted a ready reference or obtained a read grant.
    IF EXISTS (SELECT 1 FROM media.assets a WHERE a.id=ANY(asset_ids) AND
        (a.status<>'PENDING' OR a.ready_at IS NOT NULL OR a.resource_id IS NOT NULL OR a.processed_at IS NOT NULL
        OR a.visual_processing_version IS NOT NULL OR a.private_processing_version IS NOT NULL OR a.processing_source_sha256 IS NOT NULL
        OR a.object_key<>'tenants/'||p_tenant::text||'/owners/'||p_subject||'/media/'||a.id::text
        OR NOT isfinite(a.created_at) OR NOT isfinite(a.updated_at) OR NOT isfinite(a.upload_expires_at)
        OR a.upload_expires_at IS NULL OR a.upload_expires_at<=a.created_at OR greatest(a.created_at,a.updated_at)>cutoff
        OR NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=a.id AND u.asset_id=a.id
                       AND u.expires_at=a.upload_expires_at AND u.completed_at IS NULL)
        OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        OR EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=a.id))) THEN
        RETURN 'BLOCKED';
    END IF;
    INSERT INTO media.private_media_erasure_requests(change_id,tenant_id,country,owner_id,policy_revision,evidence_id,catalog_fingerprint,asset_count,queued_at)
        VALUES(p_change,p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,cardinality(asset_ids),queued);
    UPDATE media.upload_sessions u SET completed_at=queued WHERE u.asset_id=ANY(asset_ids);
    WITH reserved AS MATERIALIZED (
        SELECT a.id,greatest(a.created_at,a.updated_at) AS last_asset_update,a.upload_expires_at
        FROM media.assets a WHERE a.id=ANY(asset_ids)
    ), marked AS (
        UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=2,updated_at=queued
        FROM reserved r WHERE a.id=r.id RETURNING a.id,r.last_asset_update,r.upload_expires_at
    )
    INSERT INTO media.private_media_erasure_jobs(asset_id,change_id,asset_version,last_asset_update,upload_expires_at,next_attempt_at)
        SELECT m.id,p_change,2,m.last_asset_update,m.upload_expires_at,greatest(queued,m.upload_expires_at) FROM marked m;
    RETURN 'QUEUED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA media TO planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.private_media_erasure_status(p_tenant uuid,p_country text,p_change text)
RETURNS text LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE
        WHEN count(*) FILTER (WHERE j.completed_at IS NOT NULL)=r.asset_count THEN 'VERIFIED'
        WHEN bool_or(j.lease_until>clock_timestamp()) THEN 'RUNNING'
        WHEN bool_or(j.last_status='BLOCKED') THEN 'BLOCKED'
        WHEN bool_or(j.last_status='RETRY') THEN 'RETRY'
        ELSE 'QUEUED'
    END
    FROM media.private_media_erasure_requests r JOIN media.private_media_erasure_jobs j USING(change_id)
    WHERE r.tenant_id=p_tenant AND r.country=p_country AND (r.change_id=p_change OR EXISTS (
        SELECT 1 FROM media.private_media_erasure_reapprovals q WHERE q.original_change_id=r.change_id AND q.change_id=p_change
    ))
    GROUP BY r.asset_count;
$$;
REVOKE ALL ON FUNCTION media.private_media_erasure_status(uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.private_media_erasure_status(uuid,text,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.claim_private_media_erasure(p_token uuid,p_drain_seconds integer)
RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE claimed uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400 THEN RETURN NULL; END IF;
    WITH due AS (
        SELECT j.asset_id FROM media.private_media_erasure_jobs j WHERE j.completed_at IS NULL
            AND j.next_attempt_at<=clock_timestamp()
            AND j.upload_expires_at+make_interval(secs=>p_drain_seconds)<=clock_timestamp()
            AND (j.lease_until IS NULL OR j.lease_until<=clock_timestamp())
        ORDER BY j.next_attempt_at,j.asset_id LIMIT 1 FOR UPDATE SKIP LOCKED
    )
    UPDATE media.private_media_erasure_jobs j SET lease_token=p_token,lease_until=clock_timestamp()+interval '60 seconds',
        attempts=least(j.attempts,1000000)+1
    FROM due WHERE j.asset_id=due.asset_id RETURNING j.asset_id INTO claimed;
    RETURN claimed;
END $$;

CREATE FUNCTION media.authorize_private_media_erasure_job(p_asset uuid,p_token uuid,p_drain_seconds integer)
RETURNS TABLE(tenant_id uuid,country text,owner_id text,asset_version bigint,cutoff timestamptz,authority_change_id text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    req media.private_media_erasure_requests%ROWTYPE;
    approved_change text;
    approved_revision bigint;
    approved_evidence uuid;
    approved_catalog text;
    retained_days integer;
    observed timestamptz;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400 THEN RETURN; END IF;
    SELECT r.* INTO req FROM media.private_media_erasure_requests r JOIN media.private_media_erasure_jobs j USING(change_id)
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL;
    IF NOT FOUND THEN RETURN; END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('erasure-registry:'||req.tenant_id::text,0));
    SELECT q.change_id,q.policy_revision,q.evidence_id,q.catalog_fingerprint
        INTO approved_change,approved_revision,approved_evidence,approved_catalog
        FROM media.private_media_erasure_reapprovals q WHERE q.original_change_id=req.change_id
        ORDER BY q.policy_revision DESC LIMIT 1;
    IF NOT FOUND THEN
        approved_change:=req.change_id;
        approved_revision:=req.policy_revision;
        approved_evidence:=req.evidence_id;
        approved_catalog:=req.catalog_fingerprint;
    END IF;
    IF admin.scoped_account_erasure_approved(req.tenant_id,req.country,req.owner_id,approved_change,
        approved_revision,approved_evidence,'ERASE_PRIVATE_MEDIA_VERSIONS') IS DISTINCT FROM true THEN RETURN; END IF;
    retained_days:=configuration.scoped_account_erasure_retention_days(req.tenant_id,req.country,req.owner_id,
        approved_revision,approved_evidence,approved_catalog,'media.private_assets');
    IF retained_days IS NULL OR retained_days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(req.tenant_id,req.owner_id) IS DISTINCT FROM true THEN RETURN; END IF;
    observed:=clock_timestamp();
    RETURN QUERY SELECT req.tenant_id,req.country,req.owner_id,j.asset_version,observed-retained_days*interval '24 hours',approved_change
        FROM media.private_media_erasure_jobs j JOIN media.assets a ON a.id=j.asset_id
        WHERE j.asset_id=p_asset AND j.change_id=req.change_id AND j.completed_at IS NULL AND j.lease_token=p_token
        AND j.lease_until>observed+interval '15 seconds'
        AND j.upload_expires_at+make_interval(secs=>p_drain_seconds)<=observed
        AND j.last_asset_update<=observed-retained_days*interval '24 hours'
        AND a.tenant_id=req.tenant_id AND a.country=req.country AND a.owner_id=req.owner_id
        AND a.version=j.asset_version AND a.lifecycle_state='DELETED' AND a.status='DELETED'
        AND a.purpose='IDENTITY_DOCUMENT' AND a.classification='RESTRICTED'
        AND a.object_key='tenants/'||req.tenant_id::text||'/owners/'||req.owner_id||'/media/'||a.id::text
        AND a.upload_expires_at=j.upload_expires_at
        AND a.resource_id IS NULL AND a.ready_at IS NULL AND a.processed_at IS NULL
        AND a.visual_processing_version IS NULL AND a.private_processing_version IS NULL AND a.processing_source_sha256 IS NULL
        AND EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=a.id AND u.asset_id=a.id
                    AND u.expires_at=j.upload_expires_at AND u.completed_at IS NOT NULL)
        AND NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        AND NOT EXISTS (SELECT 1 FROM media.processing_jobs pj WHERE pj.asset_id=a.id)
        FOR UPDATE OF j;
END $$;

CREATE FUNCTION media.finish_private_media_erasure(p_asset uuid,p_token uuid,p_drain_seconds integer,p_result text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE verified_authority text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400
        OR p_result IS NULL OR p_result NOT IN ('VERIFIED','BLOCKED','RETRY') THEN RETURN false; END IF;
    IF p_result='VERIFIED' THEN
        SELECT a.authority_change_id INTO verified_authority FROM media.authorize_private_media_erasure_job(p_asset,p_token,p_drain_seconds) a;
        IF NOT FOUND THEN RETURN false; END IF;
    END IF;
    UPDATE media.private_media_erasure_jobs j SET lease_token=NULL,lease_until=NULL,last_status=p_result,
        completed_at=CASE WHEN p_result='VERIFIED' THEN clock_timestamp() ELSE NULL END,
        verified_under_change_id=verified_authority,
        next_attempt_at=clock_timestamp()+make_interval(secs=>CASE WHEN p_result='BLOCKED' THEN 300 ELSE power(2,least(j.attempts,8))::integer END)
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL AND j.lease_until>clock_timestamp();
    RETURN FOUND;
END $$;

CREATE FUNCTION media.private_media_erasure_ready() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('admin.scoped_account_erasure_approved(uuid,text,text,text,bigint,uuid,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.scoped_account_erasure_retention_days(uuid,text,text,bigint,uuid,text,text)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('identity.scoped_account_erasure_subject_effective(uuid,text)'),'EXECUTE'),false);
$$;
REVOKE ALL ON FUNCTION media.claim_private_media_erasure(uuid,integer),
    media.authorize_private_media_erasure_job(uuid,uuid,integer),
    media.finish_private_media_erasure(uuid,uuid,integer,text),
    media.private_media_erasure_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_private_media_erasure(uuid,integer),
    media.authorize_private_media_erasure_job(uuid,uuid,integer),
    media.finish_private_media_erasure(uuid,uuid,integer,text),
    media.private_media_erasure_ready() TO planext4u_media_runtime;
RESET ROLE;
