SET ROLE planext4u_booking_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM booking.slot_holds WHERE viewer_location_fingerprint IS NOT NULL) THEN
  RAISE EXCEPTION 'verified service holds require forward recovery';
 END IF;
END $$;
ALTER TABLE booking.slot_holds DROP COLUMN viewer_location_fingerprint;
RESET ROLE;
