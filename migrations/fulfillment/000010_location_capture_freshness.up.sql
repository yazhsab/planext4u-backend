BEGIN;
ALTER TABLE fulfillment.scoped_rider_locations ADD COLUMN captured_at timestamptz;
-- Historical rows recorded receipt time only. Their capture time cannot be
-- recovered safely; retain the audit data, but require a new sample for GPS.
UPDATE fulfillment.scoped_rider_locations
SET expires_at=LEAST(expires_at,statement_timestamp()) WHERE captured_at IS NULL;
COMMIT;
