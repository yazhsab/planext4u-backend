SET ROLE planext4u_fulfillment_owner;

LOCK TABLE fulfillment.carrier_product_bindings, fulfillment.carrier_product_binding_authorizations,
    fulfillment.carrier_product_events, fulfillment.product_delivery_custody IN SHARE ROW EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM fulfillment.carrier_product_bindings)
        OR EXISTS (SELECT 1 FROM fulfillment.product_delivery_custody WHERE family='CARRIER') THEN
        RAISE EXCEPTION 'cannot restore legacy carrier writers while carrier custody exists';
    END IF;
END $$;

DROP TRIGGER carrier_authorized_binding_writer ON fulfillment.carrier_product_bindings;
DROP FUNCTION fulfillment.require_authorized_carrier_binding_writer();
GRANT INSERT ON fulfillment.carrier_product_bindings, fulfillment.carrier_product_events
    TO planext4u_fulfillment_runtime;
GRANT EXECUTE ON FUNCTION fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text)
    TO planext4u_carrier_callback_runtime;

RESET ROLE;
