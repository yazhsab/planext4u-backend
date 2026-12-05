SET ROLE planext4u_payment_owner;
DROP FUNCTION payment.saved_address_booking_deposit_closed(uuid,text,uuid,uuid,uuid,text,bigint,text);
REVOKE USAGE ON SCHEMA payment FROM planext4u_booking_owner;
DROP INDEX payment.payment_saved_address_booking_capture;
DROP INDEX payment.payment_saved_address_booking_exception;
DROP INDEX payment.payment_saved_address_booking_source;
RESET ROLE;
