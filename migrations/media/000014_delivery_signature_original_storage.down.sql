SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.delivery_signature_original_uploads,media.delivery_signature_storage_namespaces IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.delivery_signature_original_uploads)
        OR EXISTS (SELECT 1 FROM media.delivery_signature_storage_namespaces) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='cannot discard delivery signature storage provenance';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION media.enqueue_unused_delivery_signature_erasure(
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
DROP FUNCTION media.read_delivery_signature_original_storage(uuid,text,uuid,uuid,uuid);
DROP FUNCTION media.close_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,bigint,text,text);
DROP FUNCTION media.seal_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text);
DROP FUNCTION media.lock_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text);
DROP FUNCTION media.create_delivery_signature_original_upload(uuid,text,uuid,uuid,uuid,uuid,text,text,text,bigint,timestamptz,timestamptz);
DROP FUNCTION media.delivery_signature_original_namespace_ready(uuid,text,uuid,text);
DROP FUNCTION media.delivery_signature_original_scope_required(uuid,text);
DROP TRIGGER delivery_signature_origin_required ON media.assets;
DROP TRIGGER delivery_signature_grant_scope_fence ON media.assets;
DROP TRIGGER delivery_signature_namespace_scope_fence ON media.delivery_signature_storage_namespaces;
DROP FUNCTION media.require_bound_delivery_signature_grant();
DROP FUNCTION media.fence_delivery_signature_namespace_scope();
DROP TRIGGER protect_bound_delivery_signature_cleanup ON media.processing_jobs;
DROP TRIGGER protect_bound_delivery_signature_upload ON media.upload_sessions;
DROP TRIGGER protect_bound_delivery_signature_asset ON media.assets;
DROP FUNCTION media.protect_bound_delivery_signature_child();
DROP FUNCTION media.protect_bound_delivery_signature_asset();
DROP TABLE media.delivery_signature_original_uploads,media.delivery_signature_storage_namespaces;
DROP FUNCTION media.protect_delivery_signature_storage_history();

RESET ROLE;
