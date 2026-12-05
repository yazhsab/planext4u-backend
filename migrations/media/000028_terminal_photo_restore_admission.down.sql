SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

DO $$
BEGIN
    LOCK TABLE media.terminal_photo_restore_reconciliations IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal photo restoration history requires receipt admission';
    END IF;
END $$;
DROP FUNCTION media.terminal_photo_restore_receipts_ready(uuid,text,uuid,text,text);

CREATE OR REPLACE FUNCTION media.bound_delivery_photo_restore_mapping_matches(p_session media.bound_delivery_photo_restore_sessions)
RETURNS boolean LANGUAGE sql VOLATILE SET search_path=pg_catalog AS $$
    SELECT media.delivery_photo_storage_namespace_ready(p_session.tenant_id,p_session.country,p_session.namespace_id,p_session.descriptor_sha256)
      AND EXISTS (SELECT 1 FROM media.bound_delivery_photo_erasure_namespaces n
          WHERE n.namespace_id=p_session.namespace_id AND n.journal_namespace_id=p_session.journal_id
            AND n.journal_descriptor_sha256=p_session.journal_descriptor_sha256);
$$;

RESET ROLE;
