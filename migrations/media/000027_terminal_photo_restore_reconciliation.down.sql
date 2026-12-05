SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

DO $$
BEGIN
    IF EXISTS(SELECT 1 FROM media.terminal_photo_restore_reconciliations) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery photo restore receipts must survive downgrade';
    END IF;
END $$;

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
    SELECT s.tenant_id,s.country,s.namespace_id FROM media.bound_delivery_photo_restore_sessions s;
$$;
DROP TABLE media.terminal_photo_restore_reconciliations;
DROP FUNCTION media.protect_terminal_photo_restore_reconciliation();
RESET ROLE;
