SET ROLE planext4u_ordering_owner;
DROP FUNCTION ordering.saved_address_shipped_product_history(uuid,text,uuid,timestamptz);
DROP FUNCTION ordering.saved_address_standard_product_shipments(ordering.orders,timestamptz);
DROP FUNCTION ordering.saved_address_shipment_minor(jsonb,text);
DROP FUNCTION ordering.saved_address_shipment_time(text);
RESET ROLE;
