SET ROLE planext4u_local_verticals_owner;
CREATE TABLE local_verticals.plan_purchase_sessions (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,owner_identity_id uuid NOT NULL,
 listing_kind text NOT NULL CHECK(listing_kind IN('HOME','CLASSIFIED')),listing_id uuid NOT NULL,plan text NOT NULL CHECK(plan IN('FEATURED','PREMIUM')),
 revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),status text NOT NULL CHECK(status IN('CREATING','PENDING','VERIFIED','REJECTED','EXPIRED','REVOKED')),
 provider_session_id text,expires_at timestamptz NOT NULL,verified_until timestamptz,price_amount_minor bigint,currency char(3),catalog_version text,payment_status text,
 created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,last_checked_at timestamptz,
 UNIQUE(tenant_id,country,provider_session_id)
);
CREATE INDEX local_verticals_plan_current_idx ON local_verticals.plan_purchase_sessions(tenant_id,country,owner_identity_id,listing_kind,listing_id,plan,created_at DESC,id DESC);
ALTER TABLE local_verticals.home_listings ADD COLUMN plan_session_id uuid REFERENCES local_verticals.plan_purchase_sessions(id);
ALTER TABLE local_verticals.classified_listings ADD COLUMN plan_session_id uuid REFERENCES local_verticals.plan_purchase_sessions(id);
GRANT SELECT,INSERT,UPDATE ON local_verticals.plan_purchase_sessions TO planext4u_local_verticals_runtime;
COMMENT ON TABLE local_verticals.plan_purchase_sessions IS 'Scoped hosted purchase references, immutable catalog price, and verified entitlement status only. No hosted bearer URLs, provider credentials, raw bank/card details or raw provider bodies are persisted.';
RESET ROLE;
