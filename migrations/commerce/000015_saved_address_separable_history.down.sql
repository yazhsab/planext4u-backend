SET ROLE planext4u_commerce_owner;
LOCK TABLE commerce.saved_address_erasure_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM commerce.saved_address_erasure_receipts WHERE retained_purchase_history) THEN
        RAISE EXCEPTION 'cannot remove receipt outcomes for separable address erasure';
    END IF;
END $$;
DROP FUNCTION commerce.saved_address_erasure_ready();
ALTER FUNCTION commerce.standalone_saved_address_erasure_ready() RENAME TO saved_address_erasure_ready;
GRANT EXECUTE ON FUNCTION commerce.saved_address_erasure_ready() TO planext4u_admin_runtime;
DROP FUNCTION commerce.saved_address_erasure_status(uuid,text,text);
DROP FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
DROP FUNCTION commerce.execute_separable_saved_address_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION commerce.execute_standalone_saved_address_erasure(uuid,text,text,text,bigint,uuid,text)
    RENAME TO execute_saved_address_erasure;
GRANT EXECUTE ON FUNCTION commerce.execute_saved_address_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
ALTER TABLE commerce.saved_address_erasure_receipts DROP COLUMN retained_purchase_history;
RESET ROLE;
