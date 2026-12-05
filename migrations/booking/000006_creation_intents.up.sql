SET ROLE planext4u_booking_owner;
CREATE TABLE booking.creation_intents (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    customer_identity_id uuid NOT NULL,
    idempotency_key varchar(128) NOT NULL,
    request_fingerprint char(64) NOT NULL,
    hold_id uuid NOT NULL UNIQUE REFERENCES booking.slot_holds(id),
    slot_id uuid NOT NULL REFERENCES booking.slots(id),
    authorized_terms jsonb NOT NULL CHECK (jsonb_typeof(authorized_terms)='object'),
    progress jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(progress)='object'),
    state text NOT NULL DEFAULT 'ACTIVE' CHECK (state IN ('ACTIVE','COMPLETED','CANCELLED')),
    next_attempt_at timestamptz,
    lease_token uuid,
    lease_until timestamptz,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts>=0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE(tenant_id,country,customer_identity_id,idempotency_key),
    CHECK ((lease_until IS NULL)=(lease_token IS NULL)),
    CHECK ((state='ACTIVE')=(next_attempt_at IS NOT NULL))
);
CREATE INDEX booking_creation_due ON booking.creation_intents(next_attempt_at,id) WHERE state='ACTIVE';
CREATE INDEX booking_creation_capacity ON booking.creation_intents(slot_id) WHERE state='ACTIVE';
COMMENT ON TABLE booking.creation_intents IS 'Immutable newly authorized booking terms, persisted before wallet/payment effects. Active intents reserve consumed holds until source or compensation is durable. No historical money inference.';
GRANT SELECT,INSERT ON booking.creation_intents TO planext4u_booking_runtime;
GRANT UPDATE(progress,state,next_attempt_at,lease_token,lease_until,attempts,updated_at) ON booking.creation_intents TO planext4u_booking_runtime;
RESET ROLE;
