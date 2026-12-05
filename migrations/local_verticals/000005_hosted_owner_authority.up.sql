SET ROLE planext4u_local_verticals_owner;

CREATE TABLE local_verticals.owner_verification_sessions (
    id uuid PRIMARY KEY,
    sequence bigserial UNIQUE NOT NULL,
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    owner_identity_id uuid NOT NULL,
    legal_name_fingerprint char(64) NOT NULL,
    provider_id text,
    status text NOT NULL CHECK (status IN ('CREATING','PENDING','VERIFIED','REJECTED','REVOKED','EXPIRED')),
    attestation_reference text,
    expires_at timestamptz NOT NULL,
    valid_until timestamptz,
    revision bigint NOT NULL CHECK (revision>0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    last_checked_at timestamptz
);
CREATE INDEX local_owner_session_current_idx ON local_verticals.owner_verification_sessions(tenant_id,country,owner_identity_id,sequence DESC);
CREATE INDEX local_owner_session_refresh_idx ON local_verticals.owner_verification_sessions(COALESCE(last_checked_at,created_at),id) WHERE status IN ('CREATING','PENDING','VERIFIED');

CREATE TABLE local_verticals.owner_verification_events (
    id uuid PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES local_verticals.owner_verification_sessions(id),
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL,
    owner_identity_id uuid NOT NULL,
    revision bigint NOT NULL,
    status text NOT NULL,
    recorded_at timestamptz NOT NULL,
    UNIQUE(session_id,revision)
);

ALTER TABLE local_verticals.owner_verifications
    ADD COLUMN valid_until timestamptz,
    ADD COLUMN provider_session_id uuid REFERENCES local_verticals.owner_verification_sessions(id);
ALTER TABLE local_verticals.owner_verifications ALTER COLUMN verified_by_identity_id DROP NOT NULL;
ALTER TABLE local_verticals.owner_verifications DROP CONSTRAINT owner_verifications_status_check;
ALTER TABLE local_verticals.owner_verifications ADD CONSTRAINT owner_verifications_status_check CHECK (status IN ('VERIFIED','REVOKED','EXPIRED'));

COMMENT ON COLUMN local_verticals.owner_verifications.valid_until IS 'Provider-attested deadline. NULL historical evidence has no current authority; migration never invents validity.';
COMMENT ON TABLE local_verticals.owner_verification_sessions IS 'Hosted identity-verification references only. No identity document contents, legal names, hosted bearer URLs or raw provider responses are stored.';
GRANT SELECT,INSERT,UPDATE ON local_verticals.owner_verification_sessions,local_verticals.owner_verification_events TO planext4u_local_verticals_runtime;
GRANT USAGE,SELECT ON SEQUENCE local_verticals.owner_verification_sessions_sequence_seq TO planext4u_local_verticals_runtime;
RESET ROLE;
