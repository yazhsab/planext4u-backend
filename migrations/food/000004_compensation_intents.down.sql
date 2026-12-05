SET ROLE planext4u_food_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM food.compensation_intents WHERE completed_at IS NULL) THEN
        RAISE EXCEPTION 'pending food compensation must be reconciled before rollback';
    END IF;
END $$;
DROP TABLE food.compensation_intents;
RESET ROLE;
