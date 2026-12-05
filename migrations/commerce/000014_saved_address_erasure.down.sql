SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts) THEN
        RAISE EXCEPTION 'cannot remove saved address erasure receipts or resurrection guards';
    END IF;
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_proc p
        JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname IN ('booking','ordering') AND p.proname='fence_saved_address_source'
          AND p.pronargs=0 AND p.prokind='f'
    ) THEN
        RAISE EXCEPTION 'remove dependent saved address source fences before rollback';
    END IF;
END $$;
DROP FUNCTION commerce.saved_address_erasure_ready();
DROP FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
DROP FUNCTION commerce.saved_address_quote_can_redact(jsonb,uuid,timestamptz);
DROP TRIGGER address_erasure_replay_fence ON commerce.checkout_commands;
DROP FUNCTION commerce.fence_checkout_address_replay();
DROP TRIGGER address_erasure_checkout_intent_fence ON commerce.checkout_place_intents;
DROP TRIGGER address_erasure_quote_fence ON commerce.checkout_quotes;
DROP TRIGGER address_erasure_scope_fence ON commerce.customer_addresses;
DROP FUNCTION commerce.fence_saved_address_write();
DROP FUNCTION commerce.saved_address_write_allowed(uuid,text,uuid);
REVOKE USAGE ON SCHEMA commerce FROM planext4u_ordering_owner,planext4u_booking_owner;
ALTER TABLE commerce.checkout_commands DROP CONSTRAINT checkout_address_replay_retired_shape, DROP COLUMN address_replay_retired_at;
ALTER TABLE commerce.checkout_quotes DROP CONSTRAINT checkout_quote_address_retired_shape, DROP COLUMN address_retired_at;
DROP FUNCTION commerce.saved_address_erased(uuid,text,uuid);
DROP TABLE commerce.saved_address_erasure_receipts;
DROP FUNCTION commerce.protect_saved_address_erasure_receipt();
RESET ROLE;
