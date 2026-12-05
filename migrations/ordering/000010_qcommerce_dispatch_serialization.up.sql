SET ROLE planext4u_ordering_owner;
CREATE VIEW ordering.qcommerce_dispatch_orders AS SELECT id,tenant_id,country,customer_identity_id,status,revision,checkout_snapshot FROM ordering.orders;
CREATE VIEW ordering.qcommerce_dispatch_shipments AS SELECT id,order_id,tenant_id,country,customer_identity_id,vendor_identity_id,status,revision,state_snapshot FROM ordering.shipments;
GRANT USAGE ON SCHEMA ordering TO planext4u_fulfillment_runtime;
GRANT SELECT ON ordering.qcommerce_dispatch_orders,ordering.qcommerce_dispatch_shipments TO planext4u_fulfillment_runtime;
CREATE FUNCTION ordering.lock_qcommerce_dispatch_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE source_id uuid;
BEGIN
 IF TG_TABLE_NAME='orders' THEN source_id=OLD.id;ELSE source_id=OLD.order_id;END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('qcommerce-order:'||OLD.tenant_id::text||':'||OLD.country||':'||source_id::text,0));
 IF TG_OP='UPDATE' AND (NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country) THEN RAISE EXCEPTION 'order scope is immutable';END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER qcommerce_order_mutation BEFORE UPDATE OR DELETE ON ordering.orders FOR EACH ROW EXECUTE FUNCTION ordering.lock_qcommerce_dispatch_mutation();
CREATE TRIGGER qcommerce_shipment_mutation BEFORE UPDATE OR DELETE ON ordering.shipments FOR EACH ROW EXECUTE FUNCTION ordering.lock_qcommerce_dispatch_mutation();
RESET ROLE;
