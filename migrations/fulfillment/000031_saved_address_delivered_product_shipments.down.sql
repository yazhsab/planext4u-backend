SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.saved_address_delivered_product_shipments_fingerprint(uuid,text,uuid,uuid,jsonb,timestamptz);
DROP FUNCTION fulfillment.saved_address_delivered_product_shipment_fingerprint(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid,timestamptz);
RESET ROLE;
