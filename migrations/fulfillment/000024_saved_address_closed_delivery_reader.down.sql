SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.saved_address_closed_deliveries(uuid,text,uuid[]);
DROP TRIGGER saved_address_delivery_outbox_fence ON fulfillment.delivery_sync_outbox;
DROP TRIGGER saved_address_delivery_write_fence ON fulfillment.delivery_tasks;
DROP FUNCTION fulfillment.fence_saved_address_delivery_mutation();
DROP INDEX fulfillment.saved_address_product_delivery_history;
RESET ROLE;
