SET ROLE planext4u_food_owner;
ALTER TABLE food.orders ADD COLUMN payment_expires_at timestamptz, ADD COLUMN last_payment_check_at timestamptz;
CREATE INDEX food_pending_payment_idx ON food.orders((COALESCE(last_payment_check_at,created_at)),id) WHERE status='PENDING_PAYMENT';
RESET ROLE;
