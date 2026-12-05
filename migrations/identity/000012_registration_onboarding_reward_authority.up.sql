SET ROLE planext4u_identity_owner;

ALTER TABLE identity.consent_evidence DROP CONSTRAINT consent_evidence_purpose_allowed;
ALTER TABLE identity.consent_evidence ADD CONSTRAINT consent_evidence_purpose_allowed CHECK(purpose IN('ANALYTICS','MARKETING','LOCATION_SERVICEABILITY','LOCATION_DELIVERY','TERMS_OF_SERVICE','PRIVACY_POLICY'));

CREATE TABLE identity.registration_reward_registrations(
 tenant_id text NOT NULL,identity_id text NOT NULL REFERENCES identity.identities(id),country char(2) NOT NULL CHECK(country IN('IN','NG')),
 first_session_id text NOT NULL,registered_at timestamptz NOT NULL,enrollment_observed_at timestamptz NOT NULL,authenticated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,identity_id),FOREIGN KEY(first_session_id,identity_id,tenant_id) REFERENCES identity.sessions(id,identity_id,tenant_id)
);
CREATE TABLE identity.registration_reward_completions(
 id uuid PRIMARY KEY,tenant_id text NOT NULL,identity_id text NOT NULL,country char(2) NOT NULL CHECK(country IN('IN','NG')),
 event_kind text NOT NULL CHECK(event_kind IN('REGISTRATION','ONBOARDING')),session_id text NOT NULL,
 authorized_terms jsonb NOT NULL CHECK(jsonb_typeof(authorized_terms)='object'),authority_seal char(64) NOT NULL,
 state text NOT NULL DEFAULT 'AUTHORIZED' CHECK(state IN('AUTHORIZED','SETTLED','REVIEW_REQUIRED')),
 progress jsonb NOT NULL DEFAULT '{}'::jsonb CHECK(jsonb_typeof(progress)='object'),
 next_attempt_at timestamptz,lease_token uuid,lease_until timestamptz,attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,identity_id,event_kind),FOREIGN KEY(tenant_id,identity_id) REFERENCES identity.registration_reward_registrations(tenant_id,identity_id),
 FOREIGN KEY(session_id,identity_id,tenant_id) REFERENCES identity.sessions(id,identity_id,tenant_id),CHECK((lease_token IS NULL)=(lease_until IS NULL))
);
CREATE INDEX registration_reward_due ON identity.registration_reward_completions(next_attempt_at,id) WHERE state='AUTHORIZED';

CREATE FUNCTION identity.lock_registration_reward_mutation() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE tenant text;subject text;
BEGIN
 IF TG_TABLE_NAME='identities' THEN IF TG_OP='INSERT' THEN tenant=NEW.tenant_id;ELSE tenant=OLD.tenant_id;END IF;
 IF TG_OP='UPDATE' THEN IF (NEW.id,NEW.tenant_id,NEW.provider,NEW.provider_subject,NEW.created_at) IS DISTINCT FROM (OLD.id,OLD.tenant_id,OLD.provider,OLD.provider_subject,OLD.created_at) THEN RAISE EXCEPTION 'registration identity source is immutable';END IF;END IF;
 ELSE IF TG_OP='INSERT' THEN subject=NEW.identity_id;ELSE subject=OLD.identity_id;END IF;
 SELECT i.tenant_id INTO tenant FROM identity.identities i WHERE i.id=subject;
 END IF;
 IF tenant IS NOT NULL THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||tenant,0));
  PERFORM pg_advisory_xact_lock(hashtextextended('registration-reward:'||tenant,0));
 END IF;
 IF TG_TABLE_NAME='sessions' THEN IF TG_OP='UPDATE' THEN IF (NEW.identity_id,NEW.tenant_id,NEW.country,NEW.device_id,NEW.device_reference,NEW.authenticated_at) IS DISTINCT FROM (OLD.identity_id,OLD.tenant_id,OLD.country,OLD.device_id,OLD.device_reference,OLD.authenticated_at) THEN RAISE EXCEPTION 'registration session source is immutable';END IF;END IF;END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER registration_reward_identity_mutation BEFORE UPDATE OR DELETE ON identity.identities FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_profile_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.profiles FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_role_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.identity_roles FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_consent_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.consent_evidence FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_deletion_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.account_deletion_requests FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_session_insert BEFORE INSERT ON identity.sessions FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();
CREATE TRIGGER registration_reward_session_mutation BEFORE UPDATE OF revoked_at,refresh_expires_at,identity_id,tenant_id,country,device_id,device_reference,authenticated_at OR DELETE ON identity.sessions FOR EACH ROW EXECUTE FUNCTION identity.lock_registration_reward_mutation();

CREATE FUNCTION identity.record_registration_reward_source() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 IF NEW.country IN('IN','NG') THEN
 INSERT INTO identity.registration_reward_registrations(tenant_id,identity_id,country,first_session_id,registered_at,enrollment_observed_at,authenticated_at)
 SELECT i.tenant_id,i.id,s.country,s.id,i.created_at,CASE WHEN i.created_at=NEW.authenticated_at AND s.id=NEW.id THEN clock_timestamp() ELSE i.created_at END,s.authenticated_at FROM identity.identities i
 CROSS JOIN LATERAL(SELECT x.country,x.id,x.authenticated_at FROM identity.sessions x WHERE x.identity_id=i.id AND x.tenant_id=i.tenant_id ORDER BY x.authenticated_at,x.id LIMIT 1)s
 WHERE i.id=NEW.identity_id AND i.tenant_id=NEW.tenant_id AND s.country IN('IN','NG') AND i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER')
 ON CONFLICT(tenant_id,identity_id) DO NOTHING;
 END IF;RETURN NEW;
END $$;
CREATE TRIGGER registration_reward_first_session AFTER INSERT ON identity.sessions FOR EACH ROW EXECUTE FUNCTION identity.record_registration_reward_source();

CREATE VIEW identity.registration_reward_subject_authority AS
 SELECT i.id identity_id,i.tenant_id,i.created_at,i.disabled_at,
 EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER') is_customer,
 COALESCE(length(trim(p.display_name))>0 AND length(p.locale)>0 AND length(p.time_zone)>0,false) profile_complete,
 EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND (d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())) deletion_effective,
 r.country registration_country,r.first_session_id,r.registered_at,r.enrollment_observed_at,r.authenticated_at
 FROM identity.identities i LEFT JOIN identity.profiles p ON p.identity_id=i.id LEFT JOIN identity.registration_reward_registrations r ON r.identity_id=i.id AND r.tenant_id=i.tenant_id;
CREATE VIEW identity.registration_reward_session_authority AS
 SELECT id,identity_id,tenant_id,country,device_reference,authenticated_at,refresh_expires_at,revoked_at FROM identity.sessions;
CREATE VIEW identity.registration_reward_consent_authority AS
 SELECT evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version FROM identity.consent_evidence WHERE purpose IN('TERMS_OF_SERVICE','PRIVACY_POLICY');
CREATE VIEW identity.registration_reward_completion_authority AS
 SELECT id,tenant_id,identity_id,country,event_kind,session_id,authorized_terms,authority_seal,created_at FROM identity.registration_reward_completions;
GRANT SELECT,INSERT ON identity.registration_reward_registrations,identity.registration_reward_completions TO planext4u_identity_runtime;
GRANT UPDATE(state,progress,next_attempt_at,lease_token,lease_until,attempts,updated_at) ON identity.registration_reward_completions TO planext4u_identity_runtime;
GRANT USAGE ON SCHEMA identity TO planext4u_wallet_runtime;
GRANT SELECT ON identity.registration_reward_subject_authority,identity.registration_reward_session_authority,identity.registration_reward_consent_authority,identity.registration_reward_completion_authority TO planext4u_wallet_runtime,planext4u_identity_runtime;

CREATE FUNCTION identity.registration_reward_devices_distinct(tenant text,region text,subject text,session_ref text,referrer text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT subject<>referrer AND EXISTS(SELECT 1 FROM identity.sessions s WHERE s.id=session_ref AND s.identity_id=subject AND s.tenant_id=tenant AND s.country=region
 AND EXISTS(SELECT 1 FROM identity.sessions r WHERE r.identity_id=referrer AND r.tenant_id=tenant AND r.country=region)
 AND NOT EXISTS(SELECT 1 FROM identity.sessions r WHERE r.identity_id=referrer AND r.tenant_id=tenant AND r.device_id=s.device_id))
$$;
REVOKE ALL ON FUNCTION identity.registration_reward_devices_distinct(text,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.registration_reward_devices_distinct(text,text,text,text,text) TO planext4u_identity_runtime,planext4u_wallet_runtime;

CREATE FUNCTION identity.social_messaging_allowed(tenant text,region text,subject text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT region ~ '^[A-Z]{2}$' AND EXISTS(SELECT 1 FROM identity.identities i WHERE i.tenant_id=tenant AND i.id=subject AND i.disabled_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND (d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())))
$$;
REVOKE ALL ON FUNCTION identity.social_messaging_allowed(text,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_social_runtime;
GRANT EXECUTE ON FUNCTION identity.social_messaging_allowed(text,text,text) TO planext4u_social_runtime;
COMMENT ON TABLE identity.registration_reward_registrations IS 'First server-authenticated customer session and original creation time; no historical award or app-store installation attestation is inferred. Server completion snapshots and private purpose-separated device evidence remain unavailable to public readers.';
RESET ROLE;
