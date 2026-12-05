SET ROLE planext4u_food_owner;
-- Only new rejection/timeout transitions enqueue work. Historical refunds must
-- be reconciled from provider evidence rather than inferred from order status.
CREATE TABLE food.compensation_intents (
    order_id uuid PRIMARY KEY REFERENCES food.orders(id),
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    customer_identity_id uuid NOT NULL,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL,
    lease_token uuid,
    lease_until timestamptz,
    completed_at timestamptz,
    created_at timestamptz NOT NULL
);
CREATE INDEX food_compensation_pending_idx ON food.compensation_intents(next_attempt_at,created_at) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE,DELETE ON food.compensation_intents TO planext4u_food_runtime;
RESET ROLE;
