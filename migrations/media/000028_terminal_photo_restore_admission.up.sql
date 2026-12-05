SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

-- Match the entire scoped set from the independent checkpoint without
-- exposing its members or verification digests to the runtime role.
CREATE FUNCTION media.terminal_photo_restore_receipts_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_expected text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_country='IN' AND (p_expected='' OR p_expected ~ '^[0-9a-f]{64}$')
        AND EXISTS(SELECT FROM media.delivery_photo_storage_namespaces n
            WHERE (n.id,n.tenant_id,n.country,n.descriptor_sha256)=(p_namespace,p_tenant,p_country,p_descriptor))
        AND (SELECT count(*)<=16384 AND COALESCE(bool_and(
                a.id IS NOT NULL AND b.asset_id IS NOT NULL AND u.id IS NOT NULL),true)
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
            WHERE (t.tenant_id,t.country,t.namespace_id)=(p_tenant,p_country,p_namespace)),false);
$$;
REVOKE ALL ON FUNCTION media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text) TO planext4u_media_runtime;

-- A terminal-only scope has no READY-photo replay items or erasure mapping.
-- The operator still proves the entire signed terminal receipt set before
-- release. An existing governed mapping must match exactly.
CREATE OR REPLACE FUNCTION media.bound_delivery_photo_restore_mapping_matches(p_session media.bound_delivery_photo_restore_sessions)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT media.delivery_photo_storage_namespace_ready(p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.descriptor_sha256)
      AND (EXISTS (SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces n
          WHERE n.namespace_id=p_session.namespace_id AND n.journal_namespace_id=p_session.journal_id
            AND n.journal_descriptor_sha256=p_session.journal_descriptor_sha256)
        OR (p_session.asset_count=0
            AND NOT EXISTS (SELECT FROM media.bound_delivery_photo_erasure_namespaces n WHERE n.namespace_id=p_session.namespace_id)
            AND EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations t
                WHERE (t.tenant_id,t.country,t.namespace_id)=(p_session.tenant_id,p_session.country,p_session.namespace_id))));
$$;

RESET ROLE;
