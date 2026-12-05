DO $$ BEGIN
  IF EXISTS(SELECT 1 FROM payment.outcome_deliveries) THEN
    RAISE EXCEPTION 'cannot discard verified payment outcome delivery history';
  END IF;
END $$;
DROP TABLE payment.outcome_deliveries;
