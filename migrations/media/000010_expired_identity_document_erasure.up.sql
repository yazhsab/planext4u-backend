SET ROLE planext4u_media_owner;

CREATE INDEX private_media_erasure_expired_candidates_idx ON media.assets(tenant_id,country,owner_id,id)
    WHERE classification='RESTRICTED' AND purpose='IDENTITY_DOCUMENT' AND lifecycle_state='EXPIRED' AND version=2;
CREATE INDEX private_media_erasure_jobs_change_idx ON media.private_media_erasure_jobs(change_id,completed_at);

ALTER FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO enqueue_private_media_erasure_v9;
REVOKE EXECUTE ON FUNCTION media.enqueue_private_media_erasure_v9(uuid,text,text,text,bigint,uuid,text) FROM planext4u_admin_runtime;

ALTER TABLE media.private_media_erasure_jobs DROP CONSTRAINT private_media_erasure_jobs_asset_version_check;
ALTER TABLE media.private_media_erasure_jobs ADD CONSTRAINT private_media_erasure_jobs_asset_version_check CHECK (asset_version IN (2,3));
ALTER TABLE media.private_media_erasure_requests DROP CONSTRAINT private_media_erasure_requests_tenant_id_country_owner_id_key;
CREATE INDEX private_media_erasure_requests_scope_idx ON media.private_media_erasure_requests(tenant_id,country,owner_id,change_id);

CREATE FUNCTION media.enqueue_private_media_erasure(p_tenant uuid,p_country text,p_subject text,p_change text,p_revision bigint,p_evidence uuid,p_catalog text)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    retained_days integer;
    cutoff timestamptz;
    queued timestamptz;
    asset_ids uuid[];
    unfinished text[];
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
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('media-private-erasure-schema-v10',0));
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
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_reapprovals q JOIN media.private_media_erasure_requests r ON r.change_id=q.original_change_id
        WHERE q.change_id=p_change AND r.tenant_id=p_tenant AND r.country=p_country AND r.owner_id=p_subject
        AND q.policy_revision=p_revision AND q.evidence_id=p_evidence AND q.catalog_fingerprint=p_catalog) THEN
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
        AND ((a.lifecycle_state='PENDING_UPLOAD' AND a.version=1) OR (a.lifecycle_state='EXPIRED' AND a.version=2))
        ORDER BY a.id LIMIT 33 FOR UPDATE) INTO asset_ids;
    IF cardinality(asset_ids) NOT BETWEEN 1 AND 32 THEN RETURN 'BLOCKED'; END IF;
    -- At version 2, EXPIRED is the first transition from PENDING_UPLOAD.
    -- Scan admission would have spent that same revision. READY, later
    -- expiration and rejection do not establish provider-write quiescence.
    IF EXISTS (SELECT 1 FROM media.assets a WHERE a.id=ANY(asset_ids) AND
        ((a.lifecycle_state='PENDING_UPLOAD' AND a.status<>'PENDING') OR (a.lifecycle_state='EXPIRED' AND a.status<>'DELETED')
        OR a.ready_at IS NOT NULL OR a.rejected_code IS NOT NULL OR a.resource_id IS NOT NULL OR a.processed_at IS NOT NULL
        OR a.visual_processing_version IS NOT NULL OR a.private_processing_version IS NOT NULL OR a.processing_source_sha256 IS NOT NULL
        OR a.object_key<>'tenants/'||p_tenant::text||'/owners/'||p_subject||'/media/'||a.id::text
        OR NOT isfinite(a.created_at) OR NOT isfinite(a.updated_at) OR NOT isfinite(a.upload_expires_at)
        OR a.upload_expires_at IS NULL OR a.upload_expires_at<=a.created_at OR greatest(a.created_at,a.updated_at)>cutoff
        OR NOT EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.id=a.id AND u.asset_id=a.id
                       AND u.expires_at=a.upload_expires_at AND (
                           (a.lifecycle_state='PENDING_UPLOAD' AND u.completed_at IS NULL) OR
                           (a.lifecycle_state='EXPIRED' AND u.completed_at>=a.upload_expires_at AND u.completed_at<=cutoff)
                       ))
        OR EXISTS (SELECT 1 FROM media.upload_sessions u WHERE u.asset_id=a.id AND u.id<>a.id)
        OR EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=a.id))) THEN
        RETURN 'BLOCKED';
    END IF;
    INSERT INTO media.private_media_erasure_requests(change_id,tenant_id,country,owner_id,policy_revision,evidence_id,catalog_fingerprint,asset_count,queued_at)
        VALUES(p_change,p_tenant,p_country,p_subject,p_revision,p_evidence,p_catalog,cardinality(asset_ids),queued);
    UPDATE media.upload_sessions u SET completed_at=COALESCE(u.completed_at,queued) WHERE u.asset_id=ANY(asset_ids);
    WITH reserved AS MATERIALIZED (
        SELECT a.id,greatest(a.created_at,a.updated_at,CASE WHEN a.lifecycle_state='EXPIRED' THEN u.completed_at END) AS last_asset_update,
            a.upload_expires_at
        FROM media.assets a JOIN media.upload_sessions u ON u.id=a.id AND u.asset_id=a.id WHERE a.id=ANY(asset_ids)
    ), marked AS (
        UPDATE media.assets a SET status='DELETED',lifecycle_state='DELETED',version=a.version+1,updated_at=queued
        FROM reserved r WHERE a.id=r.id RETURNING a.id,a.version,r.last_asset_update,r.upload_expires_at
    )
    INSERT INTO media.private_media_erasure_jobs(asset_id,change_id,asset_version,last_asset_update,upload_expires_at,next_attempt_at)
        SELECT m.id,p_change,m.version,m.last_asset_update,m.upload_expires_at,greatest(queued,m.upload_expires_at) FROM marked m;
    RETURN 'QUEUED';
END $$;
REVOKE ALL ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
RESET ROLE;
