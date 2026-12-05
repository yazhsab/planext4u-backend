SET ROLE planext4u_ordering_owner;
CREATE TABLE ordering.qcommerce_ready_dispatches(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,customer_id uuid NOT NULL,order_id uuid NOT NULL,shipment_id uuid,
 source_revision bigint NOT NULL CHECK(source_revision>0),currency char(3) NOT NULL,
 state text NOT NULL DEFAULT 'PENDING' CHECK(state IN('PENDING','SETUP_UNAVAILABLE','AUTHORIZED','CREATED','CANCELLED','REQUIRES_REVIEW')),
 setup_reason text,next_attempt_at timestamptz,lease_token uuid,lease_until timestamptz,attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 authorization_id uuid,task_id uuid,created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 CHECK((lease_token IS NULL)=(lease_until IS NULL)),
 CHECK((state IN('PENDING','SETUP_UNAVAILABLE','AUTHORIZED'))=(next_attempt_at IS NOT NULL))
);
CREATE UNIQUE INDEX qcommerce_ready_source ON ordering.qcommerce_ready_dispatches(order_id,COALESCE(shipment_id,'00000000-0000-0000-0000-000000000000'::uuid));
CREATE INDEX qcommerce_ready_due ON ordering.qcommerce_ready_dispatches(next_attempt_at,id) WHERE state IN('PENDING','SETUP_UNAVAILABLE','AUTHORIZED');
CREATE FUNCTION ordering.enqueue_qcommerce_ready_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE source_order ordering.orders%ROWTYPE;source_shipment uuid;source_revision bigint;source_currency char(3);job_id uuid;
BEGIN
 IF NEW.status<>'READY_FOR_HANDOVER' OR OLD.status=NEW.status THEN RETURN NEW;END IF;
 IF TG_TABLE_NAME='orders' THEN
  source_order=NEW;source_shipment=NULL;source_revision=NEW.revision;
  IF EXISTS(SELECT 1 FROM ordering.shipments WHERE order_id=NEW.id) THEN RETURN NEW;END IF;
 ELSE SELECT * INTO source_order FROM ordering.orders WHERE id=NEW.order_id AND tenant_id=NEW.tenant_id AND country=NEW.country;
  source_shipment=NEW.id;source_revision=NEW.revision;
 END IF;
 IF source_order.checkout_snapshot->>'fulfillment_mode'<>'Q_COMMERCE' OR source_order.checkout_snapshot->'qcommerce_route' IS NULL THEN RETURN NEW;END IF;
 source_currency=source_order.checkout_snapshot->'total'->>'currency';
 job_id=md5('qcommerce-ready:'||source_order.id::text||':'||COALESCE(source_shipment::text,''))::uuid;
 INSERT INTO ordering.qcommerce_ready_dispatches(id,tenant_id,country,customer_id,order_id,shipment_id,source_revision,currency,next_attempt_at,created_at,updated_at)
 VALUES(job_id,source_order.tenant_id,source_order.country,source_order.customer_identity_id,source_order.id,source_shipment,source_revision,source_currency,NEW.updated_at,NEW.updated_at,NEW.updated_at)
 ON CONFLICT DO NOTHING;
 RETURN NEW;
END $$;
CREATE TRIGGER qcommerce_ready_order AFTER UPDATE OF status ON ordering.orders FOR EACH ROW EXECUTE FUNCTION ordering.enqueue_qcommerce_ready_dispatch();
CREATE TRIGGER qcommerce_ready_shipment AFTER UPDATE OF status ON ordering.shipments FOR EACH ROW EXECUTE FUNCTION ordering.enqueue_qcommerce_ready_dispatch();
GRANT USAGE ON SCHEMA ordering TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON ordering.qcommerce_ready_dispatches TO planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT INSERT ON ordering.qcommerce_ready_dispatches TO planext4u_ordering_runtime;
GRANT UPDATE(state,setup_reason,next_attempt_at,lease_token,lease_until,attempts,authorization_id,task_id,updated_at) ON ordering.qcommerce_ready_dispatches TO planext4u_fulfillment_runtime;
COMMENT ON TABLE ordering.qcommerce_ready_dispatches IS 'New READY transitions only. Durable intent before automated rider task, earning tariff or OTP effects; historical ready orders are not backfilled.';
RESET ROLE;
