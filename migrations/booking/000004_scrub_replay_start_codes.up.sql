SET ROLE planext4u_booking_owner;
-- Only the encrypted booking column may retain customer start codes.
UPDATE booking.idempotency_records SET response_payload=response_payload-'start_otp' WHERE response_payload ? 'start_otp';
RESET ROLE;
