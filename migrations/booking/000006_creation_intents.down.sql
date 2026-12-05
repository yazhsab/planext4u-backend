DO $$ BEGIN
  IF EXISTS(SELECT 1 FROM booking.creation_intents) THEN
    RAISE EXCEPTION 'cannot discard authorized booking creation and financial recovery records';
  END IF;
END $$;
DROP TABLE booking.creation_intents;
