SET ROLE planext4u_commerce_owner;

LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_booking_history_fingerprint IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot discard saved address booking closure evidence';
    END IF;
END $$;

DROP FUNCTION commerce.reapply_restored_saved_address_erasure(uuid,text,uuid,text);
DROP FUNCTION commerce.reapply_restored_booking_address_erasure(uuid,text,uuid,text);
ALTER FUNCTION commerce.reapply_restored_saved_address_erasure_before_booking(uuid,text,uuid,text)
    RENAME TO reapply_restored_saved_address_erasure;

DROP FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION commerce.execute_saved_address_erasure_with_manifest(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

DROP TRIGGER saved_address_receipt_booking_closure ON commerce.saved_address_erasure_receipts;
DROP FUNCTION commerce.capture_saved_address_booking_history();
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_booking_history_fingerprint;
RESET ROLE;
