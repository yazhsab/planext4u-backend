SET ROLE planext4u_payment_owner;
DROP FUNCTION payment.saved_address_cash_topup_funding_fingerprint(uuid,text,uuid,uuid,uuid,text,bigint,text,timestamptz,timestamptz);
DROP FUNCTION payment.saved_address_checkout_wallet_marker_fingerprint(uuid,text,uuid,uuid,text,uuid,text,timestamptz,timestamptz);
RESET ROLE;
