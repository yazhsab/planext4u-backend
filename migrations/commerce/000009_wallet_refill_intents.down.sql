SET ROLE planext4u_commerce_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM commerce.wallet_refill_intents) OR EXISTS(SELECT 1 FROM commerce.checkout_processes WHERE refill_credit_expires_at IS NOT NULL) THEN
  RAISE EXCEPTION 'Wallet refill intent history must be retained';
 END IF;
END $$;
DROP TABLE commerce.wallet_refill_intents;
ALTER TABLE commerce.checkout_processes DROP COLUMN refill_credit_expires_at;
RESET ROLE;
