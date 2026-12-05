SET ROLE planext4u_fulfillment_owner;

LOCK TABLE fulfillment.rider_profiles,fulfillment.idempotency_records IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='media' AND c.relname='private_identity_document_reference_guard_installed')
    THEN RAISE EXCEPTION 'identity document reference authority is still installed'; END IF;
END $$;

DROP TRIGGER protect_private_identity_live_documents ON fulfillment.rider_profiles;
DROP TRIGGER protect_private_identity_replayed_documents ON fulfillment.idempotency_records;
DROP FUNCTION fulfillment.protect_private_identity_document_references();
DROP FUNCTION fulfillment.guard_private_identity_document_references(uuid[],uuid[]);
DROP FUNCTION fulfillment.private_identity_document_referenced(uuid);
DROP INDEX fulfillment.private_identity_live_asset_ids;
DROP INDEX fulfillment.private_identity_live_unknown;
DROP INDEX fulfillment.private_identity_replay_asset_ids;
DROP INDEX fulfillment.private_identity_replay_unknown;
DROP FUNCTION fulfillment.private_identity_document_ids(jsonb);
REVOKE USAGE ON SCHEMA fulfillment FROM planext4u_media_owner;

RESET ROLE;
