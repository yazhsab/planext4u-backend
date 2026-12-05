SET ROLE planext4u_supply_owner;

LOCK TABLE supply.vendor_documents,supply.idempotency_records IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='media' AND c.relname='private_identity_document_reference_guard_installed')
    THEN RAISE EXCEPTION 'identity document reference authority is still installed'; END IF;
END $$;

DROP TRIGGER protect_private_identity_live_documents ON supply.vendor_documents;
DROP TRIGGER protect_private_identity_replayed_documents ON supply.idempotency_records;
DROP FUNCTION supply.protect_private_identity_document_references();
DROP FUNCTION supply.guard_private_identity_document_references(uuid[],uuid[]);
DROP FUNCTION supply.private_identity_document_referenced(uuid);
DROP INDEX supply.private_identity_live_asset_ids;
DROP INDEX supply.private_identity_replay_asset_ids;
DROP INDEX supply.private_identity_replay_unknown;
DROP FUNCTION supply.private_identity_document_ids(jsonb);
REVOKE USAGE ON SCHEMA supply FROM planext4u_media_owner;

RESET ROLE;
