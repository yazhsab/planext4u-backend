SET ROLE planext4u_booking_owner;
ALTER TABLE booking.slot_holds ADD COLUMN postal_code text;
ALTER TABLE booking.bookings ADD COLUMN service_address jsonb CHECK (service_address IS NULL OR jsonb_typeof(service_address)='object');
COMMENT ON COLUMN booking.bookings.service_address IS 'Immutable customer-owned saved service destination; historical missing destinations remain null.';
RESET ROLE;
