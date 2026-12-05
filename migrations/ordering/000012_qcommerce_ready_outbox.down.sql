SET ROLE planext4u_ordering_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM ordering.qcommerce_ready_dispatches) THEN RAISE EXCEPTION 'ready dispatch intents require archival before rollback';END IF;END $$;
DROP TRIGGER qcommerce_ready_shipment ON ordering.shipments;
DROP TRIGGER qcommerce_ready_order ON ordering.orders;
DROP FUNCTION ordering.enqueue_qcommerce_ready_dispatch();
DROP TABLE ordering.qcommerce_ready_dispatches;
RESET ROLE;
