SET ROLE planext4u_wallet_owner;
CREATE TABLE wallet.registration_referral_guards(
 tenant_id uuid NOT NULL,customer_identity_id uuid NOT NULL,country char(2) NOT NULL,
 origin_kind text NOT NULL CHECK(origin_kind IN('LEGACY','ONBOARDING')),source_reference text NOT NULL,created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,customer_identity_id)
);
INSERT INTO wallet.registration_referral_guards(tenant_id,customer_identity_id,country,origin_kind,source_reference,created_at)
 SELECT DISTINCT ON(tenant_id,customer_identity_id) tenant_id,customer_identity_id,country,'LEGACY',COALESCE(purchase_reference,'historical-activated-referral'),COALESCE(activated_at,applied_at)
 FROM wallet.referral_applications WHERE activated ORDER BY tenant_id,customer_identity_id,COALESCE(activated_at,applied_at),country;
CREATE TABLE wallet.registration_reward_batches(
 id uuid PRIMARY KEY,completion_id uuid NOT NULL UNIQUE,tenant_id uuid NOT NULL,customer_identity_id uuid NOT NULL,country char(2) NOT NULL,
 policy_id uuid NOT NULL,fingerprint char(64) NOT NULL,receipt jsonb NOT NULL CHECK(jsonb_typeof(receipt)='object'),created_at timestamptz NOT NULL
);
CREATE TABLE wallet.registration_welcome_guards(
 tenant_id uuid NOT NULL,customer_identity_id uuid NOT NULL,country char(2) NOT NULL,completion_id uuid NOT NULL,policy_id uuid NOT NULL,
 outcome text NOT NULL CHECK(outcome IN('AWARDED','DISABLED','DEVICE_LIMIT')),private_device_hash char(64) NOT NULL,
 ledger_entry_id uuid REFERENCES wallet.ledger_entries(id),created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,customer_identity_id),CHECK((outcome='AWARDED')=(ledger_entry_id IS NOT NULL))
);
CREATE TABLE wallet.registration_reward_claims(
 tenant_id uuid NOT NULL,customer_identity_id uuid NOT NULL,country char(2) NOT NULL,claim_kind text NOT NULL CHECK(claim_kind IN('WELCOME','REFERRAL')),
 completion_id uuid NOT NULL,private_device_hash char(64) NOT NULL,ledger_entry_id uuid NOT NULL REFERENCES wallet.ledger_entries(id),
 peer_ledger_entry_id uuid REFERENCES wallet.ledger_entries(id),created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,customer_identity_id,claim_kind),CHECK((claim_kind='WELCOME' AND peer_ledger_entry_id IS NULL) OR (claim_kind='REFERRAL' AND peer_ledger_entry_id IS NOT NULL AND peer_ledger_entry_id<>ledger_entry_id))
);
CREATE INDEX registration_reward_device_usage ON wallet.registration_reward_claims(tenant_id,private_device_hash) WHERE claim_kind='WELCOME';
CREATE FUNCTION wallet.guard_registration_referral_activation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE g wallet.registration_referral_guards%ROWTYPE;
BEGIN
 IF TG_OP='UPDATE' AND OLD.activated AND (NEW.tenant_id,NEW.country,NEW.customer_identity_id,NEW.referral_code,NEW.purchase_reference,NEW.activated) IS DISTINCT FROM (OLD.tenant_id,OLD.country,OLD.customer_identity_id,OLD.referral_code,OLD.purchase_reference,OLD.activated) THEN RAISE EXCEPTION 'activated referral source is immutable';END IF;
 IF NEW.activated AND (TG_OP='INSERT' OR NOT OLD.activated) THEN
  INSERT INTO wallet.registration_referral_guards(tenant_id,customer_identity_id,country,origin_kind,source_reference,created_at)
  VALUES(NEW.tenant_id,NEW.customer_identity_id,NEW.country,'LEGACY',COALESCE(NEW.purchase_reference,'historical-activated-referral'),COALESCE(NEW.activated_at,NEW.applied_at)) ON CONFLICT DO NOTHING;
  SELECT * INTO g FROM wallet.registration_referral_guards WHERE tenant_id=NEW.tenant_id AND customer_identity_id=NEW.customer_identity_id;
  IF g.country<>NEW.country OR g.source_reference IS DISTINCT FROM NEW.purchase_reference THEN RAISE EXCEPTION 'referral already rewarded by another durable source';END IF;
 END IF;RETURN NEW;
END $$;
CREATE TRIGGER registration_referral_activation BEFORE INSERT OR UPDATE ON wallet.referral_applications FOR EACH ROW EXECUTE FUNCTION wallet.guard_registration_referral_activation();
GRANT SELECT,INSERT ON wallet.registration_referral_guards,wallet.registration_reward_batches,wallet.registration_reward_claims,wallet.registration_welcome_guards TO planext4u_wallet_runtime;
CREATE VIEW wallet.registration_referral_attribution AS
 SELECT a.tenant_id,a.country,a.customer_identity_id,a.referral_code,a.applied_at,a.activated,c.customer_identity_id referrer_identity_id,c.tenant_id referrer_tenant_id,c.country referrer_country
 FROM wallet.referral_applications a JOIN wallet.referral_codes c ON c.code=a.referral_code;
GRANT USAGE ON SCHEMA wallet TO planext4u_identity_runtime;
GRANT SELECT ON wallet.registration_referral_attribution TO planext4u_identity_runtime,planext4u_wallet_runtime;
COMMENT ON TABLE wallet.registration_referral_guards IS 'Global tenant/referee dedup across legacy first-purchase claims and new onboarding awards. Historical activated sources are retained without repricing or extra credits.';
RESET ROLE;
