SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.registration_reward_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country IN('IN','NG')),
 requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),reason text NOT NULL,
 fingerprint char(64) NOT NULL,policy_id uuid NOT NULL,created_at timestamptz NOT NULL
);
CREATE TABLE configuration.registration_reward_policies(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country IN('IN','NG')),version text NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),change_id text NOT NULL UNIQUE REFERENCES configuration.registration_reward_commands(change_id),
 eligible_created_from timestamptz NOT NULL,snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),fingerprint char(64) NOT NULL,published_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,version),UNIQUE(id,tenant_id,country)
);
CREATE TABLE configuration.registration_reward_heads(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,revision bigint NOT NULL CHECK(revision>0),policy_id uuid NOT NULL,active boolean NOT NULL,eligible_created_from timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country),FOREIGN KEY(policy_id,tenant_id,country) REFERENCES configuration.registration_reward_policies(id,tenant_id,country)
);
CREATE FUNCTION configuration.lock_registration_reward_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE tenant text;
BEGIN
 IF TG_OP='INSERT' THEN tenant=NEW.tenant_id::text;ELSE tenant=OLD.tenant_id::text;END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||tenant,0));
 PERFORM pg_advisory_xact_lock(hashtextextended('registration-reward:'||tenant,0));
 IF TG_TABLE_NAME='registration_reward_heads' THEN IF TG_OP='UPDATE' THEN IF (NEW.tenant_id,NEW.country,NEW.eligible_created_from) IS DISTINCT FROM (OLD.tenant_id,OLD.country,OLD.eligible_created_from) THEN RAISE EXCEPTION 'registration reward enrollment is immutable';END IF;END IF;END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER registration_reward_head_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.registration_reward_heads FOR EACH ROW EXECUTE FUNCTION configuration.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_consent_policy_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.snapshots FOR EACH ROW EXECUTE FUNCTION configuration.lock_registration_reward_mutation();
CREATE FUNCTION configuration.reject_registration_reward_policy_mutation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'published registration reward policy is immutable';END $$;
CREATE TRIGGER registration_reward_policy_immutable BEFORE UPDATE OR DELETE ON configuration.registration_reward_policies FOR EACH ROW EXECUTE FUNCTION configuration.reject_registration_reward_policy_mutation();
CREATE VIEW configuration.registration_reward_required_consents AS
 SELECT s.tenant_id,s.country,s.revision,c.value->>'purpose' purpose,c.value->>'policy_version' policy_version,
 COALESCE(c.value->'required'='true'::jsonb,false) required
 FROM configuration.snapshots s CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(s.document->'consent_policies')='array' THEN s.document->'consent_policies' ELSE '[]'::jsonb END)c;
GRANT SELECT,INSERT ON configuration.registration_reward_commands,configuration.registration_reward_policies,configuration.registration_reward_heads TO planext4u_admin_runtime;
GRANT UPDATE(revision,policy_id,active) ON configuration.registration_reward_heads TO planext4u_admin_runtime;
GRANT USAGE ON SCHEMA configuration TO planext4u_identity_runtime,planext4u_wallet_runtime;
GRANT SELECT ON configuration.registration_reward_policies,configuration.registration_reward_heads,configuration.registration_reward_required_consents TO planext4u_identity_runtime,planext4u_wallet_runtime,planext4u_admin_runtime;
GRANT SELECT(tenant_id,country,revision,document,published_at) ON configuration.snapshots TO planext4u_identity_runtime,planext4u_wallet_runtime;
COMMENT ON TABLE configuration.registration_reward_policies IS 'Explicit dual-approved amounts, original expiries and immutable enrollment cutoff; no default, historical welcome allocation or first-purchase reinterpretation.';
RESET ROLE;
