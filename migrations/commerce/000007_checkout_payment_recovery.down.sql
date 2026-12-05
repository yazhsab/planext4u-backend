SET ROLE planext4u_commerce_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM commerce.checkout_processes WHERE recovery_next_at IS NOT NULL) THEN RAISE EXCEPTION 'checkout recovery must drain before rollback'; END IF; END $$;
DROP INDEX commerce.commerce_checkout_recovery_idx;
ALTER TABLE commerce.checkout_processes DROP COLUMN recovery_next_at,DROP COLUMN recovery_lease_until,DROP COLUMN recovery_token,DROP COLUMN recovery_attempts;
RESET ROLE;
