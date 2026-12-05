SET ROLE planext4u_media_owner;

ALTER FUNCTION media.claim_private_media_erasure(uuid,integer)
    RENAME TO claim_private_media_erasure_before_v11;
ALTER FUNCTION media.authorize_private_media_erasure_job(uuid,uuid,integer)
    RENAME TO authorize_private_media_erasure_job_before_v11;
ALTER FUNCTION media.finish_private_media_erasure(uuid,uuid,integer,text)
    RENAME TO finish_private_media_erasure_before_v11;
ALTER FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO enqueue_private_media_erasure_before_v11;
REVOKE EXECUTE ON FUNCTION media.claim_private_media_erasure_before_v11(uuid,integer),
    media.authorize_private_media_erasure_job_before_v11(uuid,uuid,integer),
    media.finish_private_media_erasure_before_v11(uuid,uuid,integer,text) FROM planext4u_media_runtime;
REVOKE EXECUTE ON FUNCTION media.enqueue_private_media_erasure_before_v11(uuid,text,text,text,bigint,uuid,text)
    FROM planext4u_admin_runtime;

ALTER TABLE media.private_media_erasure_jobs DROP CONSTRAINT private_media_erasure_jobs_asset_version_check;
ALTER TABLE media.private_media_erasure_jobs ADD CONSTRAINT private_media_erasure_jobs_asset_version_check CHECK (asset_version IN (2,3,4));
CREATE INDEX private_media_erasure_ready_identity_candidates_idx ON media.assets(tenant_id,country,owner_id,id)
    WHERE classification='RESTRICTED' AND purpose='IDENTITY_DOCUMENT' AND lifecycle_state='READY' AND version=3;

CREATE VIEW media.private_identity_document_reference_guard_installed AS SELECT true AS installed;
REVOKE ALL ON media.private_identity_document_reference_guard_installed FROM PUBLIC;
GRANT USAGE ON SCHEMA media TO planext4u_supply_owner,planext4u_fulfillment_owner;
GRANT SELECT ON media.private_identity_document_reference_guard_installed TO planext4u_supply_owner,planext4u_fulfillment_owner;

-- The caller holds this admission through the transaction that persists its
-- document reference. A row lock also checks an older SERIALIZABLE snapshot.
CREATE FUNCTION media.private_identity_document_reference_allowed(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF p_asset IS NULL OR p_asset='00000000-0000-0000-0000-000000000000'
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-private-identity-reference:'||p_asset::text,0)) THEN
        RETURN false;
    END IF;
    PERFORM 1 FROM media.assets a WHERE a.id=p_asset AND a.purpose='IDENTITY_DOCUMENT' AND a.classification='RESTRICTED'
        AND a.lifecycle_state='READY' AND a.status='READY' AND a.ready_at IS NOT NULL
        FOR SHARE NOWAIT;
    RETURN FOUND;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.private_identity_document_reference_allowed(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.private_identity_document_reference_allowed(uuid) TO planext4u_supply_owner,planext4u_fulfillment_owner;

CREATE FUNCTION media.ready_identity_document_reference_authorities()
RETURNS boolean LANGUAGE plpgsql STABLE SET search_path=pg_catalog AS $$
BEGIN
    IF NOT has_schema_privilege(current_user,'supply','USAGE')
        OR NOT has_schema_privilege(current_user,'fulfillment','USAGE') THEN RETURN false; END IF;
    RETURN COALESCE(has_function_privilege(current_user,to_regprocedure('supply.private_identity_document_referenced(uuid)'),'EXECUTE'),false)
       AND COALESCE(has_function_privilege(current_user,to_regprocedure('fulfillment.private_identity_document_referenced(uuid)'),'EXECUTE'),false);
EXCEPTION WHEN invalid_schema_name OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.ready_identity_document_reference_authorities() FROM PUBLIC;

CREATE FUNCTION media.lock_unreferenced_ready_identity_document(p_asset uuid)
RETURNS boolean LANGUAGE plpgsql VOLATILE SET search_path=pg_catalog AS $$
BEGIN
    IF p_asset IS NULL OR NOT pg_try_advisory_xact_lock(hashtextextended('media-private-identity-reference:'||p_asset::text,0))
        OR NOT media.ready_identity_document_reference_authorities() THEN RETURN false; END IF;
    RETURN supply.private_identity_document_referenced(p_asset) IS FALSE
        AND fulfillment.private_identity_document_referenced(p_asset) IS FALSE;
EXCEPTION WHEN undefined_function OR invalid_schema_name OR insufficient_privilege OR lock_not_available THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.lock_unreferenced_ready_identity_document(uuid) FROM PUBLIC;

CREATE FUNCTION media.ready_identity_document_approval_authority()
RETURNS boolean LANGUAGE plpgsql STABLE SET search_path=pg_catalog AS $$
BEGIN
    IF NOT has_schema_privilege(current_user,'admin','USAGE') THEN RETURN false; END IF;
    RETURN COALESCE(has_function_privilege(current_user,
        to_regprocedure('admin.ready_identity_document_erasure_approved(uuid,text,text,text,bigint,uuid)'),'EXECUTE'),false);
EXCEPTION WHEN invalid_schema_name OR insufficient_privilege THEN RETURN false;
END $$;
REVOKE ALL ON FUNCTION media.ready_identity_document_approval_authority() FROM PUBLIC;

-- The old executor can replay its old scope, but its approval can never be
-- recorded as the authorization for an unfinished READY erasure round.
CREATE FUNCTION media.require_ready_identity_document_reapproval()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    original media.private_media_erasure_requests%ROWTYPE;
BEGIN
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j WHERE j.change_id=NEW.original_change_id AND j.asset_version=4) THEN
        SELECT * INTO STRICT original FROM media.private_media_erasure_requests WHERE change_id=NEW.original_change_id;
        IF NOT media.ready_identity_document_approval_authority() THEN
            RAISE SQLSTATE 'P4M02' USING MESSAGE='READY identity document reapproval is unavailable';
        END IF;
        IF admin.ready_identity_document_erasure_approved(original.tenant_id,original.country,original.owner_id,
            NEW.change_id,NEW.policy_revision,NEW.evidence_id) IS DISTINCT FROM true THEN
            RAISE SQLSTATE 'P4M02' USING MESSAGE='READY identity document reapproval requires exact authority';
        END IF;
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION media.require_ready_identity_document_reapproval() FROM PUBLIC;
CREATE TRIGGER require_ready_identity_document_reapproval BEFORE INSERT ON media.private_media_erasure_reapprovals
    FOR EACH ROW EXECUTE FUNCTION media.require_ready_identity_document_reapproval();

CREATE FUNCTION media.enqueue_private_media_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-erasure-schema-v11',0));
    RETURN media.enqueue_private_media_erasure_before_v11(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence,p_catalog);
EXCEPTION WHEN SQLSTATE 'P4M02' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.enqueue_private_media_erasure_v11(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    retained_days integer;
    cutoff timestamptz;
    queued timestamptz;
    asset_ids uuid[]:=ARRAY[]::uuid[];
    ready_ids uuid[];
    unfinished text[];
    original_change text;
    original_revision bigint;
    candidate uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_tenant IS NULL
        OR p_country IS NULL OR p_country NOT IN ('IN','NG') OR p_subject IS NULL
        OR p_subject !~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$' OR position('..' in p_subject)>0
        OR p_change IS NULL OR p_change !~ '^change-[a-f0-9]{64}$'
        OR p_revision IS NULL OR p_revision<=0 OR p_evidence IS NULL OR p_catalog IS NULL OR p_catalog !~ '^[a-f0-9]{64}$' THEN
        RETURN 'BLOCKED';
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-erasure-schema-v11',0));
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-erasure-schema-v10',0));
    IF NOT media.ready_identity_document_approval_authority() OR NOT media.ready_identity_document_reference_authorities() THEN
        RETURN 'BLOCKED';
    END IF;
    IF admin.ready_identity_document_erasure_approved(p_tenant,p_country,p_subject,p_change,p_revision,p_evidence) IS DISTINCT FROM true THEN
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
        AND r.catalog_fingerprint=p_catalog AND EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j
            WHERE j.change_id=r.change_id AND j.asset_version=4)) THEN
        RETURN 'QUEUED';
    END IF;
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_reapprovals q JOIN media.private_media_erasure_requests r ON r.change_id=q.original_change_id
        WHERE q.change_id=p_change AND r.tenant_id=p_tenant AND r.country=p_country AND r.owner_id=p_subject
        AND q.policy_revision=p_revision AND q.evidence_id=p_evidence AND q.catalog_fingerprint=p_catalog
        AND EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j WHERE j.change_id=r.change_id AND j.asset_version=4)) THEN
        RETURN 'QUEUED';
    END IF;
    queued:=clock_timestamp();
    cutoff:=queued-retained_days*interval '24 hours';
    -- The scope lock allows one unfinished round. Finished rounds keep their
    -- own job set and can never add keys on replay.
    SELECT ARRAY(SELECT r.change_id FROM media.private_media_erasure_requests r
        WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.owner_id=p_subject
        AND NOT (SELECT count(*)=r.asset_count AND bool_and(j.completed_at IS NOT NULL)
                 FROM media.private_media_erasure_jobs j WHERE j.change_id=r.change_id)
        LIMIT 2) INTO unfinished;
    IF cardinality(unfinished)>1 THEN RETURN 'BLOCKED'; END IF;
    IF cardinality(unfinished)=1 THEN
        original_change:=unfinished[1];
        SELECT r.policy_revision INTO original_revision FROM media.private_media_erasure_requests r WHERE r.change_id=original_change;
        -- A later approved revision can resume the same incomplete job set.
        -- It cannot add a key, replace the original request or change a completed receipt.
        IF p_revision<=original_revision
            OR EXISTS (SELECT 1 FROM media.private_media_erasure_jobs j
                WHERE j.change_id=original_change AND j.asset_version<>4)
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
        AND a.lifecycle_state='READY' AND a.version=3 ORDER BY a.id LIMIT 33) INTO ready_ids;
    IF cardinality(ready_ids) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    FOREACH candidate IN ARRAY ready_ids LOOP
        -- A retained or uncertain READY original is outside this round. A
        -- source writer first takes the shared form of the same asset fence.
        IF NOT media.lock_unreferenced_ready_identity_document(candidate) THEN CONTINUE; END IF;
        BEGIN
            PERFORM 1 FROM media.assets a WHERE a.id=candidate AND a.tenant_id=p_tenant AND a.country=p_country
                AND a.owner_id=p_subject AND a.classification='RESTRICTED' AND a.purpose='IDENTITY_DOCUMENT'
                AND a.lifecycle_state='READY' AND a.version=3 FOR UPDATE NOWAIT;
        EXCEPTION WHEN lock_not_available THEN CONTINUE;
        END;
        IF FOUND THEN asset_ids:=array_append(asset_ids,candidate); END IF;
    END LOOP;
    IF cardinality(asset_ids)=0 THEN RETURN 'BLOCKED'; END IF;
    PERFORM 1 FROM media.upload_sessions u WHERE u.asset_id=ANY(asset_ids) ORDER BY u.asset_id,u.id FOR UPDATE NOWAIT;
    -- This cohort adds the first READY original from synchronous identity
    -- scanning. Its upload is completed and there is no processing job.
    -- The worker separately proves provider-side write exclusion.
    IF EXISTS (SELECT 1 FROM media.assets a WHERE a.id=ANY(asset_ids) AND
        (a.status<>'READY' OR a.ready_at IS NULL OR NOT isfinite(a.ready_at) OR a.ready_at<a.created_at OR a.ready_at>cutoff
        OR a.rejected_code IS NOT NULL OR a.resource_id IS NOT NULL OR a.processed_at IS NOT NULL
        OR a.visual_processing_version IS NOT NULL OR a.private_processing_version IS NOT NULL OR a.processing_source_sha256 IS NOT NULL
        OR a.object_key<>'tenants/'||p_tenant::text||'/owners/'||p_subject||'/media/'||a.id::text
        OR NOT isfinite(a.created_at) OR NOT isfinite(a.updated_at) OR NOT isfinite(a.upload_expires_at)
        OR a.upload_expires_at IS NULL OR a.upload_expires_at<=a.created_at OR greatest(a.created_at,a.updated_at)>cutoff
        OR NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=a.id AND u.asset_id=a.id
                       AND u.expires_at=a.upload_expires_at AND u.completed_at=a.ready_at)
        OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        OR EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=a.id))) THEN
        RETURN 'BLOCKED';
    END IF;
    INSERT INTO media.private_media_erasure_requests(change_id,tenant_id,country,owner_id,policy_revision,evidence_id,catalog_fingerprint,asset_count,queued_at)
        VALUES(p_change,p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,cardinality(asset_ids),queued);
    WITH reserved AS MATERIALIZED (
        SELECT a.id,greatest(a.created_at,a.updated_at,a.ready_at,u.completed_at) AS last_asset_update,
            a.upload_expires_at
        FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id WHERE a.id=ANY(asset_ids)
    ), marked AS (
        UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=a.version+1,updated_at=queued
        FROM reserved r WHERE a.id=r.id RETURNING a.id,a.version,r.last_asset_update,r.upload_expires_at
    )
    INSERT INTO media.private_media_erasure_jobs(asset_id,change_id,asset_version,last_asset_update,upload_expires_at,next_attempt_at)
        SELECT m.id,p_change,m.version,m.last_asset_update,m.upload_expires_at,greatest(queued,m.upload_expires_at) FROM marked m;
    RETURN 'QUEUED';
EXCEPTION WHEN lock_not_available OR SQLSTATE 'P4M02' THEN RETURN 'BLOCKED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_private_media_erasure_v11(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure_v11(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

CREATE FUNCTION media.claim_private_media_erasure_cohort(p_token uuid,p_drain_seconds integer,p_include_ready boolean)
RETURNS uuid LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE claimed uuid;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400 THEN RETURN NULL; END IF;
    WITH due AS (
        SELECT j.asset_id FROM media.private_media_erasure_jobs j WHERE j.completed_at IS NULL
            AND (p_include_ready OR j.asset_version IN (2,3))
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


CREATE FUNCTION media.authorize_private_media_erasure_cohort(p_asset uuid,p_token uuid,p_drain_seconds integer,p_include_ready boolean)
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
    tombstone_version bigint;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400 THEN RETURN; END IF;
    SELECT j.asset_version INTO tombstone_version FROM media.private_media_erasure_jobs j
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL
        AND (p_include_ready OR j.asset_version IN (2,3));
    IF NOT FOUND THEN RETURN; END IF;
    SELECT r.* INTO req FROM media.private_media_erasure_requests r JOIN media.private_media_erasure_jobs j USING(change_id)
        WHERE j.asset_id=p_asset;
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
    IF tombstone_version=4 THEN
        IF NOT media.ready_identity_document_approval_authority() THEN RETURN; END IF;
        IF admin.ready_identity_document_erasure_approved(req.tenant_id,req.country,req.owner_id,approved_change,
            approved_revision,approved_evidence) IS DISTINCT FROM true THEN RETURN; END IF;
    ELSIF admin.scoped_account_erasure_approved(req.tenant_id,req.country,req.owner_id,approved_change,
        approved_revision,approved_evidence,'ERASE_PRIVATE_MEDIA_VERSIONS') IS DISTINCT FROM true THEN RETURN; END IF;
    retained_days:=configuration.scoped_account_erasure_retention_days(req.tenant_id,req.country,req.owner_id,
        approved_revision,approved_evidence,approved_catalog,'media.private_assets');
    IF retained_days IS NULL OR retained_days NOT BETWEEN 0 AND 36500
        OR identity.scoped_account_erasure_subject_effective(req.tenant_id,req.owner_id) IS DISTINCT FROM true THEN RETURN; END IF;
    IF tombstone_version=4 AND NOT media.lock_unreferenced_ready_identity_document(p_asset) THEN RETURN; END IF;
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
        AND a.resource_id IS NULL AND a.processed_at IS NULL
        AND (j.asset_version IN (2,3) AND a.ready_at IS NULL
            OR j.asset_version=4 AND p_include_ready AND a.rejected_code IS NULL AND isfinite(a.ready_at)
                AND a.ready_at>=a.created_at AND a.ready_at<=j.last_asset_update)
        AND a.visual_processing_version IS NULL AND a.private_processing_version IS NULL AND a.processing_source_sha256 IS NULL
        AND EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=a.id AND u.asset_id=a.id
                    AND u.expires_at=j.upload_expires_at AND u.completed_at IS NOT NULL
                    AND (j.asset_version IN (2,3) OR u.completed_at=a.ready_at))
        AND NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        AND NOT EXISTS (SELECT 1 FROM media.processing_jobs pj WHERE pj.asset_id=a.id)
        FOR UPDATE OF j;
END $$;


CREATE FUNCTION media.finish_private_media_erasure_cohort(p_asset uuid,p_token uuid,p_drain_seconds integer,p_result text,p_include_ready boolean)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE verified_authority text;
BEGIN
    IF current_setting('transaction_isolation')<>'read committed' OR p_asset IS NULL OR p_token IS NULL
        OR p_drain_seconds IS NULL OR p_drain_seconds NOT BETWEEN 1 AND 86400
        OR p_result IS NULL OR p_result NOT IN ('VERIFIED','BLOCKED','RETRY') THEN RETURN false; END IF;
    IF p_result='VERIFIED' THEN
        SELECT a.authority_change_id INTO verified_authority FROM media.authorize_private_media_erasure_cohort(p_asset,p_token,p_drain_seconds,p_include_ready) a;
        IF NOT FOUND THEN RETURN false; END IF;
    END IF;
    UPDATE media.private_media_erasure_jobs j SET lease_token=NULL,lease_until=NULL,last_status=p_result,
        completed_at=CASE WHEN p_result='VERIFIED' THEN clock_timestamp() ELSE NULL END,
        verified_under_change_id=verified_authority,
        next_attempt_at=clock_timestamp()+make_interval(secs=>CASE WHEN p_result='BLOCKED' THEN 300 ELSE power(2,least(j.attempts,8))::integer END)
        WHERE j.asset_id=p_asset AND j.lease_token=p_token AND j.completed_at IS NULL AND j.lease_until>clock_timestamp()
        AND (p_include_ready OR j.asset_version IN (2,3));
    RETURN FOUND;
END $$;


REVOKE ALL ON FUNCTION media.claim_private_media_erasure_cohort(uuid,integer,boolean),
    media.authorize_private_media_erasure_cohort(uuid,uuid,integer,boolean),
    media.finish_private_media_erasure_cohort(uuid,uuid,integer,text,boolean) FROM PUBLIC;

-- Keep the legacy ABI usable without ever leasing or finishing a READY
-- tombstone. The versioned ABI can process both durable cohorts.
CREATE FUNCTION media.claim_private_media_erasure(p_token uuid,p_drain_seconds integer)
RETURNS uuid LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.claim_private_media_erasure_cohort(p_token,p_drain_seconds,false);
$$;
CREATE FUNCTION media.authorize_private_media_erasure_job(p_asset uuid,p_token uuid,p_drain_seconds integer)
RETURNS TABLE(tenant_id uuid,country text,owner_id text,asset_version bigint,cutoff timestamptz,authority_change_id text)
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT * FROM media.authorize_private_media_erasure_cohort(p_asset,p_token,p_drain_seconds,false);
$$;
CREATE FUNCTION media.finish_private_media_erasure(p_asset uuid,p_token uuid,p_drain_seconds integer,p_result text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.finish_private_media_erasure_cohort(p_asset,p_token,p_drain_seconds,p_result,false);
$$;

CREATE FUNCTION media.claim_private_media_erasure_v11(p_token uuid,p_drain_seconds integer)
RETURNS uuid LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.claim_private_media_erasure_cohort(p_token,p_drain_seconds,true);
$$;
CREATE FUNCTION media.authorize_private_media_erasure_job_v11(p_asset uuid,p_token uuid,p_drain_seconds integer)
RETURNS TABLE(tenant_id uuid,country text,owner_id text,asset_version bigint,cutoff timestamptz,authority_change_id text)
LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT * FROM media.authorize_private_media_erasure_cohort(p_asset,p_token,p_drain_seconds,true);
$$;
CREATE FUNCTION media.finish_private_media_erasure_v11(p_asset uuid,p_token uuid,p_drain_seconds integer,p_result text)
RETURNS boolean LANGUAGE sql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.finish_private_media_erasure_cohort(p_asset,p_token,p_drain_seconds,p_result,true);
$$;
CREATE FUNCTION media.private_media_erasure_ready_v11()
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT media.private_media_erasure_ready() AND media.ready_identity_document_reference_authorities()
        AND media.ready_identity_document_approval_authority();
$$;

REVOKE ALL ON FUNCTION media.claim_private_media_erasure(uuid,integer),
    media.authorize_private_media_erasure_job(uuid,uuid,integer),
    media.finish_private_media_erasure(uuid,uuid,integer,text),
    media.claim_private_media_erasure_v11(uuid,integer),
    media.authorize_private_media_erasure_job_v11(uuid,uuid,integer),
    media.finish_private_media_erasure_v11(uuid,uuid,integer,text),
    media.private_media_erasure_ready_v11() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.claim_private_media_erasure(uuid,integer),
    media.authorize_private_media_erasure_job(uuid,uuid,integer),
    media.finish_private_media_erasure(uuid,uuid,integer,text),
    media.claim_private_media_erasure_v11(uuid,integer),
    media.authorize_private_media_erasure_job_v11(uuid,uuid,integer),
    media.finish_private_media_erasure_v11(uuid,uuid,integer,text),
    media.private_media_erasure_ready_v11() TO planext4u_media_runtime;

RESET ROLE;
