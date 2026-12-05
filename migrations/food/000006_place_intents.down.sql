SET ROLE planext4u_food_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM food.place_intents) THEN
  RAISE EXCEPTION 'food placement authority/history must be reconciled and archived before rollback';
 END IF;
END $$;
DROP TABLE food.place_intents;
RESET ROLE;
