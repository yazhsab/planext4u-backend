SET ROLE planext4u_commerce_owner;
ALTER TABLE commerce.checkout_processes ADD COLUMN recovery_next_at timestamptz;
ALTER TABLE commerce.checkout_processes ADD COLUMN recovery_lease_until timestamptz;
ALTER TABLE commerce.checkout_processes ADD COLUMN recovery_token uuid;
ALTER TABLE commerce.checkout_processes ADD COLUMN recovery_attempts integer NOT NULL DEFAULT 0;
CREATE INDEX commerce_checkout_recovery_idx ON commerce.checkout_processes(recovery_next_at) WHERE recovery_next_at IS NOT NULL;
RESET ROLE;
