SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.social_reward_policy_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
 policy_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,payload jsonb NOT NULL,created_at timestamptz NOT NULL
);
CREATE TABLE configuration.social_reward_policies(
 id uuid NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),revision bigint NOT NULL CHECK(revision>0),
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),change_id text NOT NULL REFERENCES configuration.social_reward_policy_commands(change_id) DEFERRABLE INITIALLY DEFERRED,created_at timestamptz NOT NULL,
 PRIMARY KEY(id,revision),UNIQUE(tenant_id,country,id,revision),UNIQUE(tenant_id,country,revision)
);
CREATE TABLE configuration.social_reward_policy_heads(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,policy_id uuid NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 PRIMARY KEY(tenant_id,country),FOREIGN KEY(tenant_id,country,policy_id,revision) REFERENCES configuration.social_reward_policies(tenant_id,country,id,revision)
);
CREATE FUNCTION configuration.lock_social_reward_policy_mutation() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE tenant text;region text;
BEGIN
 IF TG_OP='INSERT' THEN tenant=NEW.tenant_id::text;region=NEW.country;ELSE tenant=OLD.tenant_id::text;region=OLD.country;END IF;
 IF TG_OP='UPDATE' AND(NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.policy_id<>OLD.policy_id)THEN RAISE EXCEPTION 'social reward policy scope is immutable';END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended('social-policy:'||tenant||':'||region,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER social_reward_policy_head_mutation BEFORE INSERT OR UPDATE OR DELETE ON configuration.social_reward_policy_heads FOR EACH ROW EXECUTE FUNCTION configuration.lock_social_reward_policy_mutation();
GRANT USAGE ON SCHEMA configuration TO planext4u_social_owner,planext4u_social_runtime;
GRANT SELECT ON configuration.social_reward_policies,configuration.social_reward_policy_heads TO planext4u_social_owner,planext4u_social_runtime,planext4u_admin_runtime;
GRANT SELECT ON configuration.social_reward_policy_commands TO planext4u_social_owner;
GRANT SELECT,INSERT ON configuration.social_reward_policy_commands,configuration.social_reward_policies,configuration.social_reward_policy_heads TO planext4u_admin_runtime;
GRANT UPDATE(revision) ON configuration.social_reward_policy_heads TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.social_reward_policies IS 'Immutable independently approved non-monetary creator reward rules. No enabled program, rate or threshold is seeded. Qualified first-party views are not proof of human viewing or ad earnings.';
RESET ROLE;
