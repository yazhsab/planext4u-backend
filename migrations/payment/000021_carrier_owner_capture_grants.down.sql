SET ROLE planext4u_payment_owner;
REVOKE EXECUTE ON FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text)
    FROM planext4u_fulfillment_owner,planext4u_ordering_owner;
REVOKE USAGE ON SCHEMA payment FROM planext4u_fulfillment_owner,planext4u_ordering_owner;
RESET ROLE;
