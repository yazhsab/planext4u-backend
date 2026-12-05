SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_product_history_fingerprint IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard saved address product closure evidence';
    END IF;
END $$;

DROP FUNCTION commerce.saved_address_erasure_ready();
ALTER FUNCTION commerce.saved_address_erasure_ready_before_product() RENAME TO saved_address_erasure_ready;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
DROP FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text);
ALTER FUNCTION commerce.reapply_restored_saved_address_erasure_before_product(uuid,text,uuid,text) RENAME TO reapply_restored_saved_address_erasure;
DROP FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION commerce.execute_saved_address_erasure_before_product(uuid,text,text,text,bigint,uuid,text) RENAME TO execute_saved_address_erasure;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
DROP TRIGGER saved_address_receipt_product_closure ON commerce.saved_address_erasure_receipts;
DROP FUNCTION commerce.capture_saved_address_product_history();
DROP FUNCTION commerce.saved_address_exact_product_fingerprint(uuid,text,uuid,timestamptz);
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_product_history_fingerprint;
RESET ROLE;
