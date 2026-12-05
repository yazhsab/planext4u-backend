SET ROLE planext4u_booking_owner;
DROP TRIGGER supplier_source_mutation ON booking.bookings;
DROP FUNCTION booking.lock_supplier_source_mutation();
RESET ROLE;
