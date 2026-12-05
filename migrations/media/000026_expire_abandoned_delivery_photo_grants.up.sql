SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

CREATE INDEX delivery_photo_unclosed_grant_expiry_idx
    ON media.delivery_photo_uploads(tenant_id,grant_expires_at,asset_id)
    WHERE original_version_id IS NULL AND closed_at IS NULL;

-- The active descriptor authorizes maintenance for its tenant. Older
-- generations use their own immutable descriptors for the logical transition.
CREATE FUNCTION media.expire_abandoned_delivery_photo_grants(p_tenant uuid,p_namespace uuid,p_descriptor text)
RETURNS integer LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    candidate record;
    expired integer:=0;
    observed timestamptz:=clock_timestamp();
BEGIN
    IF current_setting('transaction_isolation')<>'read committed'
        OR media.bound_delivery_photo_restore_scope_available(p_tenant,'IN') IS NOT TRUE
        OR NOT pg_try_advisory_xact_lock_shared(hashtextextended('media-delivery-photo-storage-schema',0))
        OR media.delivery_photo_storage_namespace_ready(p_tenant,'IN',p_namespace,p_descriptor) IS NOT TRUE THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo expiry authority unavailable';
    END IF;

    FOR candidate IN
        SELECT b.asset_id,b.rider_id,b.task_id,b.namespace_id,n.descriptor_sha256
        FROM media.delivery_photo_uploads b
        JOIN media.delivery_photo_storage_namespaces n ON n.id=b.namespace_id AND n.tenant_id=b.tenant_id AND n.country=b.country
        JOIN media.assets a ON a.id=b.asset_id AND a.tenant_id=b.tenant_id AND a.country=b.country
            AND a.owner_id=b.rider_id::text AND a.resource_id=b.task_id::text
        JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
        WHERE b.tenant_id=p_tenant AND b.country='IN'
            AND b.original_version_id IS NULL AND b.closed_at IS NULL AND b.grant_expires_at<=observed
            AND a.purpose='DELIVERY_PHOTO' AND a.lifecycle_state='PENDING_UPLOAD' AND a.version=1
            AND a.upload_expires_at=b.grant_expires_at AND u.expires_at=b.grant_expires_at AND u.completed_at IS NULL
            AND NOT EXISTS (SELECT 1 FROM media.processing_jobs j WHERE j.asset_id=b.asset_id)
        ORDER BY b.grant_expires_at,b.asset_id LIMIT 32 FOR UPDATE OF a SKIP LOCKED
    LOOP
        IF media.close_delivery_photo_upload(p_tenant,'IN',candidate.rider_id,candidate.task_id,candidate.asset_id,
            candidate.namespace_id,candidate.descriptor_sha256,1,NULL,'EXPIRED',NULL) IS NOT TRUE THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo expiry transition refused';
        END IF;
        expired:=expired+1;
    END LOOP;
    RETURN expired;
END $$;
REVOKE ALL ON FUNCTION media.expire_abandoned_delivery_photo_grants(uuid,uuid,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.expire_abandoned_delivery_photo_grants(uuid,uuid,text) TO planext4u_media_runtime;
RESET ROLE;
