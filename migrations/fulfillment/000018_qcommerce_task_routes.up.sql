SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.delivery_tasks DROP CONSTRAINT delivery_tasks_distance_meters_check;
ALTER TABLE fulfillment.delivery_tasks ADD CONSTRAINT delivery_tasks_distance_meters_check CHECK(distance_meters>=0);
CREATE VIEW fulfillment.qcommerce_dispatch_territories AS SELECT id,tenant_id,country,region_id,center_latitude,center_longitude,radius_km,postal_codes FROM fulfillment.territories;
GRANT SELECT ON fulfillment.qcommerce_dispatch_territories TO planext4u_fulfillment_runtime,planext4u_admin_runtime,planext4u_commerce_runtime;
CREATE FUNCTION fulfillment.lock_qcommerce_territory_mutation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('qcommerce:'||OLD.tenant_id::text,0));
 IF TG_OP='UPDATE' AND (NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country) THEN RAISE EXCEPTION 'territory scope is immutable';END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;END $$;
CREATE TRIGGER qcommerce_territory_mutation BEFORE UPDATE OR DELETE ON fulfillment.territories FOR EACH ROW EXECUTE FUNCTION fulfillment.lock_qcommerce_territory_mutation();
CREATE UNIQUE INDEX qcommerce_task_scoped_id ON fulfillment.delivery_tasks(id,tenant_id,country);
CREATE TABLE fulfillment.qcommerce_inventory_claims (
 reservation_id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,order_id uuid NOT NULL,
 UNIQUE(tenant_id,country,reservation_id,order_id)
);
CREATE TABLE fulfillment.qcommerce_task_routes (
 task_id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,
 source_fingerprint char(64) NOT NULL,routing_snapshot jsonb NOT NULL CHECK(jsonb_typeof(routing_snapshot)='object'),
 reservation_id uuid NOT NULL,order_id uuid NOT NULL,
 dedicated_rider_ids uuid[] NOT NULL CHECK(cardinality(dedicated_rider_ids) BETWEEN 1 AND 100),
 offered_rider_ids uuid[] NOT NULL DEFAULT '{}',created_at timestamptz NOT NULL,
 FOREIGN KEY(task_id,tenant_id,country) REFERENCES fulfillment.delivery_tasks(id,tenant_id,country),
 FOREIGN KEY(tenant_id,country,reservation_id,order_id) REFERENCES fulfillment.qcommerce_inventory_claims(tenant_id,country,reservation_id,order_id)
);
CREATE TABLE fulfillment.qcommerce_offer_notifications (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,task_id uuid NOT NULL REFERENCES fulfillment.qcommerce_task_routes(task_id),
 task_revision bigint NOT NULL,rider_id uuid NOT NULL,created_at timestamptz NOT NULL,
 next_attempt_at timestamptz NOT NULL,lease_token uuid,lease_until timestamptz,attempts integer NOT NULL DEFAULT 0,
 completed_at timestamptz,outcome text CHECK(outcome IN('ACCEPTED','WITHDRAWN','EXPIRED')),
 UNIQUE(task_id,task_revision,rider_id),CHECK((lease_token IS NULL)=(lease_until IS NULL)),CHECK((completed_at IS NULL)=(outcome IS NULL))
);
CREATE INDEX qcommerce_offer_notifications_due ON fulfillment.qcommerce_offer_notifications(next_attempt_at,id) WHERE completed_at IS NULL;
CREATE VIEW fulfillment.qcommerce_order_task_states AS SELECT t.tenant_id,t.country,t.order_id,t.shipment_id,t.id AS task_id,t.status
 FROM fulfillment.delivery_tasks t JOIN fulfillment.qcommerce_task_routes r ON r.task_id=t.id AND r.tenant_id=t.tenant_id AND r.country=t.country;
GRANT USAGE ON SCHEMA fulfillment TO planext4u_ordering_runtime;
GRANT SELECT ON fulfillment.qcommerce_order_task_states TO planext4u_ordering_runtime;
GRANT SELECT,INSERT ON fulfillment.qcommerce_task_routes,fulfillment.qcommerce_offer_notifications TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON fulfillment.qcommerce_inventory_claims TO planext4u_fulfillment_runtime;
GRANT UPDATE(offered_rider_ids) ON fulfillment.qcommerce_task_routes TO planext4u_fulfillment_runtime;
GRANT UPDATE(next_attempt_at,lease_token,lease_until,attempts,completed_at,outcome) ON fulfillment.qcommerce_offer_notifications TO planext4u_fulfillment_runtime;
COMMENT ON TABLE fulfillment.qcommerce_task_routes IS 'Immutable accepted order route and dedicated rider authority; client task seeds cannot create their own audience.';
RESET ROLE;
