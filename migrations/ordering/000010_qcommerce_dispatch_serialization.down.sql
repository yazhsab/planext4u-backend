SET ROLE planext4u_ordering_owner;
DROP TRIGGER qcommerce_shipment_mutation ON ordering.shipments;
DROP TRIGGER qcommerce_order_mutation ON ordering.orders;
DROP FUNCTION ordering.lock_qcommerce_dispatch_mutation();
DROP VIEW ordering.qcommerce_dispatch_shipments,ordering.qcommerce_dispatch_orders;
RESET ROLE;
