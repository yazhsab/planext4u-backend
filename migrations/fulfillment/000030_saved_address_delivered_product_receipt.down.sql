SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.saved_address_delivered_product_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz);
ALTER TABLE fulfillment.delivery_tasks ENABLE TRIGGER saved_address_delivery_write_fence;
RESET ROLE;
