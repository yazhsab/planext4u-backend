SET ROLE planext4u_fulfillment_owner;
LOCK TABLE fulfillment.delivery_tasks,fulfillment.carrier_product_bindings,fulfillment.carrier_product_events,
    fulfillment.product_delivery_custody IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM fulfillment.carrier_product_bindings)
        OR EXISTS (SELECT 1 FROM fulfillment.carrier_product_events)
        OR EXISTS (SELECT 1 FROM fulfillment.product_delivery_custody WHERE family='CARRIER') THEN
        RAISE EXCEPTION 'cannot discard carrier Product custody evidence';
    END IF;
END $$;
DROP TRIGGER carrier_product_task_fence ON fulfillment.delivery_tasks;
DROP TABLE fulfillment.carrier_product_events;
DROP TABLE fulfillment.carrier_product_bindings;
DROP TABLE fulfillment.product_delivery_custody;
DROP FUNCTION fulfillment.enforce_carrier_product_event();
DROP FUNCTION fulfillment.enforce_carrier_product_order_fence();
DROP FUNCTION fulfillment.reject_carrier_product_history_mutation();
RESET ROLE;
