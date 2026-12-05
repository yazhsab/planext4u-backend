SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_restore_manifests IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_restore_manifests) THEN
        RAISE EXCEPTION 'cannot discard saved address restore evidence';
    END IF;
END $$;

DROP FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text);

CREATE OR REPLACE FUNCTION commerce.fence_checkout_address_replay()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP<>'INSERT' AND OLD.address_replay_retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'retired address replay is immutable';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id,OLD.command_type,OLD.idempotency_key) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.command_type,NEW.idempotency_key) THEN
        RAISE EXCEPTION 'checkout replay scope is immutable';
    END IF;
    IF NEW.address_replay_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
        RAISE EXCEPTION 'retiring address replays requires the owner';
    END IF;
    IF NEW.command_type IN ('ADDRESS_CREATE','ADDRESS_UPDATE','QUOTE','PLACE') AND
        NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address replay cannot be written';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION commerce.fence_saved_address_write()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND (OLD.tenant_id,OLD.country,OLD.customer_identity_id) IS DISTINCT FROM
        (NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN RAISE EXCEPTION 'saved address source scope is immutable'; END IF;
    IF TG_TABLE_NAME='checkout_quotes' THEN
        IF TG_OP='UPDATE' AND OLD.address_retired_at IS NOT NULL THEN RAISE EXCEPTION 'retired checkout quote is immutable'; END IF;
        IF NEW.address_retired_at IS NOT NULL AND current_user <> 'planext4u_commerce_owner' THEN
            RAISE EXCEPTION 'redacting quote addresses requires the owner';
        END IF;
    END IF;
    IF NOT commerce.saved_address_write_allowed(NEW.tenant_id,NEW.country,NEW.customer_identity_id) THEN
        RAISE SQLSTATE 'P4E02' USING MESSAGE='saved address source cannot be written';
    END IF;
    RETURN NEW;
END $$;

DROP FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION commerce.execute_saved_address_erasure_without_manifest(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
DROP FUNCTION commerce.saved_address_replay_locator(text,text,text,timestamptz);
DROP TABLE commerce.saved_address_restore_manifests;
RESET ROLE;
