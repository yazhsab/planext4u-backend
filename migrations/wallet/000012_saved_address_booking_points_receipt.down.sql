SET ROLE planext4u_wallet_owner;
DROP FUNCTION wallet.saved_address_booking_points_debit_closed(uuid,text,uuid,uuid,uuid,bigint,timestamptz);
REVOKE USAGE ON SCHEMA wallet FROM planext4u_booking_owner;
DROP INDEX wallet.saved_address_booking_point_reversal;
DROP INDEX wallet.saved_address_booking_point_debit;
RESET ROLE;
