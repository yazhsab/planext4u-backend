SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

CREATE TABLE media.legacy_terminal_photo_restore_reconciliations (
    asset_id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country text NOT NULL CHECK (country='IN'),
    namespace_id uuid NOT NULL,
    descriptor_sha256 text NOT NULL,
    restore_id uuid NOT NULL,
    checkpoint_sha256 text NOT NULL,
    evidence_sha256 text NOT NULL,
    verification_sha256 text NOT NULL,
    owner_facts jsonb NOT NULL CHECK (jsonb_typeof(owner_facts)='object'),
    provider_observed_at timestamptz NOT NULL CHECK (isfinite(provider_observed_at)),
    reconciled_at timestamptz NOT NULL DEFAULT clock_timestamp() CHECK (isfinite(reconciled_at)),
    CHECK ('00000000-0000-0000-0000-000000000000'::uuid<>ALL(ARRAY[asset_id,tenant_id,namespace_id,restore_id])),
    CHECK (descriptor_sha256 ~ '^[0-9a-f]{64}$' AND checkpoint_sha256 ~ '^[0-9a-f]{64}$'
        AND evidence_sha256 ~ '^[0-9a-f]{64}$' AND verification_sha256 ~ '^[0-9a-f]{64}$'
        AND repeat('0',64)<>ALL(ARRAY[descriptor_sha256,checkpoint_sha256,evidence_sha256,verification_sha256]))
);
CREATE INDEX legacy_terminal_photo_restore_scope_idx
    ON media.legacy_terminal_photo_restore_reconciliations(namespace_id,asset_id);
REVOKE ALL ON media.legacy_terminal_photo_restore_reconciliations
    FROM PUBLIC,planext4u_media_runtime,planext4u_admin_runtime,planext4u_media_bound_photo_erasure_runtime;
CREATE TRIGGER legacy_terminal_photo_restore_immutable
    BEFORE UPDATE OR DELETE ON media.legacy_terminal_photo_restore_reconciliations
    FOR EACH ROW EXECUTE FUNCTION media.protect_terminal_photo_restore_reconciliation();
CREATE TRIGGER legacy_terminal_photo_restore_no_truncate
    BEFORE TRUNCATE ON media.legacy_terminal_photo_restore_reconciliations
    FOR EACH STATEMENT EXECUTE FUNCTION media.protect_terminal_photo_restore_reconciliation();
ALTER TABLE media.legacy_terminal_photo_restore_reconciliations ENABLE ALWAYS TRIGGER legacy_terminal_photo_restore_immutable;
ALTER TABLE media.legacy_terminal_photo_restore_reconciliations ENABLE ALWAYS TRIGGER legacy_terminal_photo_restore_no_truncate;

-- Read the exact owner facts which the operator already authenticated and
-- locked. Avoid retaining storage locators or session credentials in receipts.
CREATE FUNCTION media.legacy_terminal_photo_owner_facts(p_asset uuid,p_tenant uuid)
RETURNS jsonb LANGUAGE sql STABLE SET search_path=pg_catalog SET TimeZone='UTC' AS $$
    SELECT jsonb_build_object(
        'owner_id',a.owner_id,'task_id',a.resource_id,'state',a.lifecycle_state,'revision',a.version,
        'grant_sha256',a.checksum_sha256,'grant_content_type',a.content_type,'grant_size_bytes',a.size_bytes,
        'grant_created_at',a.created_at,'grant_expires_at',a.upload_expires_at,'updated_at',a.updated_at,
        'upload_completed_at',u.completed_at,'processing_source_sha256',COALESCE(a.processing_source_sha256,''),
        'terminal_reason',COALESCE(a.rejected_code,''),'job_created_at',j.created_at,'job_completed_at',j.completed_at,'job_attempts',j.attempts)
    FROM media.assets a
    JOIN media.upload_sessions u ON u.asset_id=a.id AND u.id=a.id
        AND (u.created_at,u.expires_at)=(a.created_at,a.upload_expires_at)
    LEFT JOIN media.processing_jobs j ON j.asset_id=a.id
    WHERE a.id=p_asset AND a.tenant_id=p_tenant AND a.country='IN' AND a.purpose='DELIVERY_PHOTO'
        AND a.classification='CONFIDENTIAL' AND a.version>=2
        AND (a.status,a.lifecycle_state) IN (('DELETED','EXPIRED'),('DELETED','DELETED'),('QUARANTINED','REJECTED'))
        AND a.ready_at IS NULL AND a.processed_at IS NULL AND a.private_processing_version IS NULL
        AND a.visual_processing_version IS NULL
        AND a.object_key='tenants/'||p_tenant::text||'/owners/'||a.owner_id||'/media/'||p_asset::text
        AND NOT EXISTS (SELECT FROM media.upload_sessions extra WHERE extra.asset_id=a.id AND extra.id<>u.id)
        AND NOT EXISTS (SELECT FROM media.delivery_photo_uploads WHERE asset_id=a.id)
        AND NOT EXISTS (SELECT FROM media.unused_delivery_photo_tombstones WHERE asset_id=a.id)
        AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_restore_items WHERE asset_id=a.id)
        AND NOT EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE asset_id=a.id)
        AND CASE WHEN j.asset_id IS NULL THEN COALESCE(a.processing_source_sha256,'')=''
            ELSE (j.tenant_id,j.country,j.owner_id)=(a.tenant_id,a.country,a.owner_id)
                AND j.lease_token IS NULL AND j.lease_until IS NULL AND j.completed_at IS NOT NULL
                AND j.created_at>=a.created_at AND j.completed_at>=j.created_at END;
$$;
REVOKE ALL ON FUNCTION media.legacy_terminal_photo_owner_facts(uuid,uuid) FROM PUBLIC;

CREATE FUNCTION media.legacy_terminal_photo_receipts_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_expected text)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_country='IN' AND p_expected ~ '^[0-9a-f]{64}$'
        AND NOT EXISTS (SELECT FROM media.delivery_photo_storage_namespaces WHERE id=p_namespace)
        AND NOT EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE namespace_id=p_namespace)
        AND count(*) BETWEEN 1 AND 16384
        AND COALESCE(bool_and(((t.tenant_id,t.country,t.descriptor_sha256)=(p_tenant,p_country,p_descriptor)
            AND t.owner_facts=media.legacy_terminal_photo_owner_facts(t.asset_id,t.tenant_id)) IS TRUE),false)
        AND encode(sha256(convert_to(string_agg(
            t.asset_id::text||':'||t.verification_sha256,chr(10) ORDER BY t.asset_id),'UTF8')),'hex')=p_expected,false)
    FROM media.legacy_terminal_photo_restore_reconciliations t
    WHERE t.namespace_id=p_namespace;
$$;
REVOKE ALL ON FUNCTION media.legacy_terminal_photo_receipts_ready(uuid,text,uuid,text,text) FROM PUBLIC;

CREATE FUNCTION media.bound_terminal_photo_restore_receipts_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_expected text)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_country='IN' AND (p_expected='' OR p_expected ~ '^[0-9a-f]{64}$')
        AND EXISTS(SELECT FROM media.delivery_photo_storage_namespaces n
            WHERE (n.id,n.tenant_id,n.country,n.descriptor_sha256)=(p_namespace,p_tenant,p_country,p_descriptor))
        AND (SELECT count(*)<=16384 AND COALESCE(bool_and(
                a.id IS NOT NULL AND b.asset_id IS NOT NULL AND u.id IS NOT NULL
                AND CASE WHEN b.original_version_id IS NULL THEN NOT EXISTS (SELECT FROM media.processing_jobs any_job WHERE any_job.asset_id=t.asset_id)
                    AND a.processing_source_sha256 IS NULL
                    ELSE j.asset_id IS NOT NULL AND a.processing_source_sha256=b.grant_checksum_sha256
                        AND (j.attempts>0 OR t.replayed_at IS NOT NULL) END),true)
            AND COALESCE(encode(sha256(convert_to(string_agg(
                t.asset_id::text||':'||t.verification_sha256,chr(10) ORDER BY t.asset_id),'UTF8')),'hex'),'')=p_expected
            FROM media.terminal_photo_restore_reconciliations t
            LEFT JOIN media.delivery_photo_uploads b ON b.asset_id=t.asset_id
                AND (b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id,b.terminal_state,b.closed_at)
                    =(t.tenant_id,t.country,t.namespace_id,t.owner_id,t.task_id,t.terminal_state,t.closed_at)
                AND b.sealed_at IS NULL AND b.derived_version_id IS NULL
            LEFT JOIN media.assets a ON a.id=b.asset_id
                AND (a.tenant_id,a.country,a.owner_id,a.resource_id,a.lifecycle_state,a.version,a.updated_at)
                    =(t.tenant_id,t.country,t.owner_id::text,t.task_id::text,t.terminal_state,t.asset_revision,t.closed_at)
                AND (a.object_key,a.checksum_sha256,a.content_type,a.size_bytes,a.created_at,a.upload_expires_at)
                    =(b.original_key,b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at)
                AND a.status=CASE t.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
                AND a.rejected_code IS NOT DISTINCT FROM b.terminal_reason
                AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL'
                AND a.ready_at IS NULL AND a.processed_at IS NULL
                AND a.private_processing_version IS NULL AND a.visual_processing_version IS NULL
            LEFT JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
                AND (u.created_at,u.expires_at,u.completed_at)=(b.grant_created_at,b.grant_expires_at,b.closed_at)
            LEFT JOIN media.processing_jobs j ON j.asset_id=t.asset_id
                AND (j.tenant_id,j.country,j.owner_id,j.completed_at)=(t.tenant_id,t.country,t.owner_id::text,t.closed_at)
                AND j.lease_token IS NULL AND j.lease_until IS NULL AND j.created_at=b.queued_at
            WHERE (t.tenant_id,t.country,t.namespace_id)=(p_tenant,p_country,p_namespace)),false);
$$;
REVOKE ALL ON FUNCTION media.bound_terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION media.terminal_photo_restore_receipts_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_expected text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT CASE WHEN EXISTS(SELECT FROM media.legacy_terminal_photo_restore_reconciliations WHERE namespace_id=p_namespace)
        THEN media.legacy_terminal_photo_receipts_ready(p_tenant,p_country,p_namespace,p_descriptor,p_expected)
        ELSE media.bound_terminal_photo_restore_receipts_ready(p_tenant,p_country,p_namespace,p_descriptor,p_expected) END;
$$;
REVOKE ALL ON FUNCTION media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text) TO planext4u_media_runtime;

CREATE OR REPLACE FUNCTION media.bound_delivery_photo_restore_required_scopes()
RETURNS TABLE(tenant_id uuid,country text,namespace_id uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT original.tenant_id,original.country,n.namespace_id
    FROM media.bound_delivery_photo_erasure_namespaces n
    JOIN media.delivery_photo_storage_namespaces original ON original.id=n.namespace_id
    WHERE n.enabled
    UNION
    SELECT r.tenant_id,r.country,r.namespace_id FROM media.bound_delivery_photo_erasure_requests r
    UNION
    SELECT s.tenant_id,s.country,s.namespace_id FROM media.bound_delivery_photo_restore_sessions s
    UNION
    SELECT t.tenant_id,t.country,t.namespace_id FROM media.terminal_photo_restore_reconciliations t
    UNION
    SELECT t.tenant_id,t.country,t.namespace_id FROM media.legacy_terminal_photo_restore_reconciliations t;
$$;

CREATE OR REPLACE FUNCTION media.bound_delivery_photo_restore_mapping_matches(p_session media.bound_delivery_photo_restore_sessions)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT CASE WHEN EXISTS(SELECT FROM media.legacy_terminal_photo_restore_reconciliations WHERE namespace_id=p_session.namespace_id)
        THEN p_session.asset_count=0
            AND NOT EXISTS (SELECT FROM media.delivery_photo_storage_namespaces WHERE id=p_session.namespace_id)
            AND NOT EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE namespace_id=p_session.namespace_id)
            AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_restore_items i
                WHERE (i.tenant_id,i.country,i.namespace_id,i.restore_id)=
                    (p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.restore_id))
            AND NOT EXISTS (SELECT FROM media.legacy_terminal_photo_restore_reconciliations t WHERE t.namespace_id=p_session.namespace_id
                AND ((t.tenant_id,t.country,t.descriptor_sha256) IS DISTINCT FROM
                        (p_session.tenant_id,p_session.country,p_session.descriptor_sha256)
                    OR t.owner_facts IS DISTINCT FROM media.legacy_terminal_photo_owner_facts(t.asset_id,t.tenant_id)))
        ELSE media.delivery_photo_storage_namespace_ready(p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.descriptor_sha256)
            AND (EXISTS (SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces n
                WHERE n.namespace_id=p_session.namespace_id AND n.journal_namespace_id=p_session.journal_id
                    AND n.journal_descriptor_sha256=p_session.journal_descriptor_sha256)
                OR (p_session.asset_count=0
                    AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_erasure_namespaces n WHERE n.namespace_id=p_session.namespace_id)
                    AND EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations t
                        WHERE (t.tenant_id,t.country,t.namespace_id)=(p_session.tenant_id,p_session.country,p_session.namespace_id)))) END;
$$;

RESET ROLE;
