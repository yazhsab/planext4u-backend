SET ROLE planext4u_admin_owner;
LOCK TABLE admin.changes IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM admin.changes c WHERE c.command->>'domain'='POLICY'
        AND c.command->>'action'='ERASE_READY_IDENTITY_DOCUMENT_VERSIONS') THEN
        RAISE EXCEPTION 'cannot discard ready identity document erasure approval authority';
    END IF;
END $$;
DROP FUNCTION admin.ready_identity_document_erasure_approved(uuid,text,text,text,bigint,uuid);
DROP INDEX admin.ready_identity_document_erasure_approval_events;
RESET ROLE;
