CREATE SCHEMA bankverification AUTHORIZATION planext4u_bankverification_owner;
REVOKE ALL ON SCHEMA bankverification FROM PUBLIC;
SET ROLE planext4u_bankverification_owner;
CREATE TABLE bankverification.sessions (
 id uuid PRIMARY KEY,
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL CHECK (country='IN'),
 subject_id uuid NOT NULL,
 application_role text NOT NULL CHECK (application_role IN ('VENDOR','RIDER')),
 reference text NOT NULL UNIQUE CHECK (reference ~ '^bankref_[a-f0-9]{32}$'),
 expected_name text NOT NULL CHECK (char_length(expected_name) BETWEEN 2 AND 120),
 provider_id text,
 status text NOT NULL CHECK (status IN ('CREATING','PENDING','VERIFIED','REJECTED','EXPIRED')),
 expires_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL,
 revision bigint NOT NULL CHECK (revision>0)
);
CREATE INDEX bankverification_scope_idx ON bankverification.sessions (tenant_id,country,subject_id,application_role,created_at DESC);
COMMENT ON TABLE bankverification.sessions IS 'Opaque provider sessions and onboarding name only. No account numbers, credentials, hosted URLs or provider response payloads.';
GRANT USAGE ON SCHEMA bankverification TO planext4u_bankverification_runtime;
GRANT SELECT,INSERT,UPDATE ON bankverification.sessions TO planext4u_bankverification_runtime;
RESET ROLE;
SET ROLE planext4u_bankverification_owner;
CREATE TABLE bankverification.events (
 id uuid PRIMARY KEY,
 session_id uuid NOT NULL REFERENCES bankverification.sessions(id),
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL,
 subject_id uuid NOT NULL,
 application_role text NOT NULL,
 revision bigint NOT NULL,
 status text NOT NULL,
 recorded_at timestamptz NOT NULL,
 UNIQUE(session_id,revision)
);
GRANT SELECT,INSERT ON bankverification.events TO planext4u_bankverification_runtime;
REVOKE UPDATE,DELETE ON bankverification.events FROM planext4u_bankverification_runtime;
RESET ROLE;
