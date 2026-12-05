SET ROLE planext4u_payment_owner;

DROP FUNCTION payment.saved_address_cash_topup_funding_closed(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz);
DROP FUNCTION payment.saved_address_booking_wallet_marker_closed(uuid,text,uuid,uuid,uuid,text,timestamptz);
REVOKE USAGE ON SCHEMA payment FROM planext4u_wallet_owner;

RESET ROLE;
