SET ROLE planext4u_fulfillment_owner;
CREATE TABLE fulfillment.delivery_sync_outbox (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL, country char(2) NOT NULL,
 task_id uuid NOT NULL REFERENCES fulfillment.delivery_tasks(id), task_revision bigint NOT NULL,
 payload jsonb NOT NULL CHECK (jsonb_typeof(payload)='object'),
 attempts integer NOT NULL DEFAULT 0, next_attempt_at timestamptz NOT NULL,
 lease_token uuid, lease_until timestamptz, completed_at timestamptz,
 created_at timestamptz NOT NULL,
 UNIQUE (task_id,task_revision)
);
CREATE INDEX fulfillment_delivery_sync_pending ON fulfillment.delivery_sync_outbox (next_attempt_at,created_at) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE ON fulfillment.delivery_sync_outbox TO planext4u_fulfillment_runtime;
COMMENT ON TABLE fulfillment.delivery_sync_outbox IS 'Ordered delivery lifecycle synchronization. Opaque IDs and verified evidence metadata only; no OTP, coordinates, address or image bytes.';
RESET ROLE;
