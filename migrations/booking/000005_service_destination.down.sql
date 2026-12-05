SET ROLE planext4u_booking_owner;
ALTER TABLE booking.bookings DROP COLUMN service_address;
ALTER TABLE booking.slot_holds DROP COLUMN postal_code;
RESET ROLE;
