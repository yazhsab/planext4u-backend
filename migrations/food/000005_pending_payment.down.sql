SET ROLE planext4u_food_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM food.orders WHERE status='PENDING_PAYMENT') THEN
        RAISE EXCEPTION 'pending food payments must be reconciled before rollback';
    END IF;
END $$;
DROP INDEX food.food_pending_payment_idx;
ALTER TABLE food.orders DROP COLUMN payment_expires_at, DROP COLUMN last_payment_check_at;
RESET ROLE;
