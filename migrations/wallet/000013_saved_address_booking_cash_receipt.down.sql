SET ROLE planext4u_wallet_owner;
DROP FUNCTION wallet.saved_address_booking_cash_debit_closed(uuid,text,uuid,uuid,uuid,uuid,bigint,text,timestamptz);
DROP INDEX wallet.saved_address_cash_funding_reversal;
RESET ROLE;
