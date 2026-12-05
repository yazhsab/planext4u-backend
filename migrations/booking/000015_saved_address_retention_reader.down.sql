SET ROLE planext4u_booking_owner;
DROP TRIGGER booking_saved_address_scope_fence ON booking.bookings;
DROP TRIGGER booking_creation_saved_address_scope_fence ON booking.creation_intents;
DROP FUNCTION booking.fence_saved_address_source();
DROP FUNCTION booking.saved_address_history_retained(uuid,text,uuid,uuid[]);
REVOKE USAGE ON SCHEMA booking FROM planext4u_commerce_owner;
DROP INDEX booking.saved_address_booking_replay_wrapped_destination;
DROP INDEX booking.saved_address_booking_replay_destination;
RESET ROLE;
