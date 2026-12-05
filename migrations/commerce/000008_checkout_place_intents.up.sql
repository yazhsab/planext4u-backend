SET ROLE planext4u_commerce_owner;
CREATE TABLE commerce.checkout_place_intents (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    customer_identity_id uuid NOT NULL,
    idempotency_key varchar(128) NOT NULL CHECK (length(idempotency_key) BETWEEN 16 AND 128),
    request_fingerprint char(64) NOT NULL,
    authorized_terms jsonb NOT NULL CHECK (jsonb_typeof(authorized_terms)='object'),
    progress jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(progress)='object'),
    state varchar(16) NOT NULL DEFAULT 'ACTIVE' CHECK (state IN ('ACTIVE','COMPLETED','CANCELLED')),
    next_attempt_at timestamptz,
    lease_until timestamptz,
    lease_token uuid,
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (tenant_id,country,customer_identity_id,idempotency_key),
    CHECK ((lease_until IS NULL) = (lease_token IS NULL)),
    CHECK ((state = 'ACTIVE') = (next_attempt_at IS NOT NULL))
);
CREATE INDEX checkout_place_intents_due ON commerce.checkout_place_intents(next_attempt_at,id) WHERE state='ACTIVE';
COMMENT ON TABLE commerce.checkout_place_intents IS 'New authorized placements only. No inference or backfill from historical payments.';
GRANT SELECT,INSERT ON commerce.checkout_place_intents TO planext4u_commerce_runtime;
GRANT UPDATE(progress,state,next_attempt_at,lease_until,lease_token,attempts,updated_at)
    ON commerce.checkout_place_intents TO planext4u_commerce_runtime;
RESET ROLE;
