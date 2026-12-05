SET ROLE planext4u_payment_owner;
DROP FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text);
RESET ROLE;
