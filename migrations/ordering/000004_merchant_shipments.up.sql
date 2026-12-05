SET ROLE planext4u_ordering_owner;
CREATE TABLE ordering.shipments (
 id uuid PRIMARY KEY,
 order_id uuid NOT NULL REFERENCES ordering.orders(id) ON DELETE CASCADE,
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 customer_identity_id uuid NOT NULL,
 vendor_identity_id uuid NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),
 status text NOT NULL,
 state_snapshot jsonb NOT NULL CHECK(jsonb_typeof(state_snapshot)='object'),
 created_at timestamptz NOT NULL,
 updated_at timestamptz NOT NULL,
 UNIQUE(order_id,vendor_identity_id)
);
CREATE INDEX ordering_vendor_shipment_queue_idx ON ordering.shipments(tenant_id,country,vendor_identity_id,status,updated_at,id);
CREATE TABLE ordering.shipment_rejection_compensations (
 shipment_id uuid PRIMARY KEY REFERENCES ordering.shipments(id),
 order_id uuid NOT NULL REFERENCES ordering.orders(id),
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 customer_identity_id uuid NOT NULL,
 vendor_identity_id uuid NOT NULL,
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 next_attempt_at timestamptz NOT NULL,
 lease_until timestamptz,
 lease_token uuid,
 completed_at timestamptz,
 created_at timestamptz NOT NULL
);
CREATE INDEX ordering_shipment_rejection_due_idx ON ordering.shipment_rejection_compensations(next_attempt_at,created_at) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE,DELETE ON ordering.shipments,ordering.shipment_rejection_compensations TO planext4u_ordering_runtime;
RESET ROLE;
