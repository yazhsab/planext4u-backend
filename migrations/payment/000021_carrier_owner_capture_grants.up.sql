SET ROLE planext4u_payment_owner;
GRANT USAGE ON SCHEMA payment TO planext4u_fulfillment_owner,planext4u_ordering_owner;
GRANT EXECUTE ON FUNCTION payment.verify_carrier_prepaid_product_capture(uuid,text,uuid,uuid,text,text,bigint,text)
    TO planext4u_fulfillment_owner,planext4u_ordering_owner;
RESET ROLE;
