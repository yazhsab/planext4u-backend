SET ROLE planext4u_wallet_owner;
DROP FUNCTION wallet.saved_address_checkout_points_debit_fingerprint(uuid,text,uuid,uuid,text,uuid,bigint,timestamptz,timestamptz);
REVOKE USAGE ON SCHEMA wallet FROM planext4u_commerce_owner;
RESET ROLE;
