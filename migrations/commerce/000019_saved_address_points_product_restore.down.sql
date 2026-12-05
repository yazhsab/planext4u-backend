SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_product_history_proof_version=2) THEN
        RAISE EXCEPTION 'cannot discard saved address points product closure evidence';
    END IF;
END $$;

DROP FUNCTION commerce.saved_address_erasure_ready();
ALTER FUNCTION commerce.saved_address_erasure_ready_before_points() RENAME TO saved_address_erasure_ready;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;

DROP FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz);
ALTER FUNCTION commerce.saved_address_exact_product_fingerprint_v1(uuid,text,uuid,timestamptz)
    RENAME TO saved_address_exact_product_fingerprint;

CREATE OR REPLACE FUNCTION commerce.capture_saved_address_product_history()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE fingerprint text;
BEGIN
    -- Exact original receipts can be restored offline. Normal dispatch
    -- supplies and rechecks the authoritative history in the erasure tx.
    IF current_user<>'planext4u_commerce_owner' THEN RETURN NEW; END IF;
    fingerprint:=commerce.saved_address_exact_product_fingerprint(NEW.tenant_id,NEW.country,NEW.customer_identity_id,
        NEW.erased_at-NEW.retention_days*interval '24 hours');
    IF fingerprint IS NULL THEN RAISE check_violation USING MESSAGE='product closure changed during saved address erasure'; END IF;
    IF fingerprint<>'' THEN NEW.retained_product_history_fingerprint:=fingerprint; END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION commerce.capture_saved_address_product_history() FROM PUBLIC;

DROP FUNCTION commerce.saved_address_points_product_fingerprint(uuid,text,uuid,timestamptz);
DROP FUNCTION commerce.saved_address_product_minor(jsonb,text);
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_product_history_proof_version;
RESET ROLE;
