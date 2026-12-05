SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.carrier_delivery_recovery_candidates(uuid,text,text,uuid,uuid,integer);
DROP INDEX fulfillment.carrier_product_binding_generation_scan;
RESET ROLE;
