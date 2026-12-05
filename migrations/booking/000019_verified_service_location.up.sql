SET ROLE planext4u_booking_owner;
ALTER TABLE booking.slot_holds
 ADD COLUMN viewer_location_fingerprint text CHECK (viewer_location_fingerprint ~ '^[0-9a-f]{64}$');
RESET ROLE;
