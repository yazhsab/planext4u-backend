BEGIN;
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM fulfillment.scoped_rider_locations WHERE captured_at IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot discard recorded GPS capture timestamps';
  END IF;
END $$;
ALTER TABLE fulfillment.scoped_rider_locations DROP COLUMN captured_at;
-- Expiry is deliberately not renewed when reverting the metadata column.
COMMIT;
