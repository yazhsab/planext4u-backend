SET ROLE planext4u_fulfillment_owner;
DROP FUNCTION fulfillment.saved_address_routing_retained(uuid,text,uuid,uuid[]);
REVOKE USAGE ON SCHEMA fulfillment FROM planext4u_commerce_owner;
DROP INDEX fulfillment.saved_address_route_destination;
DROP INDEX fulfillment.saved_address_route_customer;
RESET ROLE;
