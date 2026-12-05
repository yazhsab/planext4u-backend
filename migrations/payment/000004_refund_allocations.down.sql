SET ROLE planext4u_payment_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM payment.refund_allocations) THEN RAISE EXCEPTION 'refund allocation audit records require archive before rollback'; END IF; END $$;
DROP TABLE payment.refund_allocations;
RESET ROLE;
