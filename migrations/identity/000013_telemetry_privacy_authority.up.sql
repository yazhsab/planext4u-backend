SET ROLE planext4u_identity_owner;
CREATE VIEW identity.telemetry_subject_authority AS
 SELECT i.tenant_id::text tenant_id,i.id::text identity_id,i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER') active,
 COALESCE(c.granted,false) analytics_allowed,COALESCE(c.version,0) analytics_consent_version,
 COALESCE(d.status,'') deletion_status,d.effective_at deletion_effective_at
 FROM identity.identities i
 LEFT JOIN LATERAL(SELECT granted,version FROM identity.consent_evidence WHERE identity_id=i.id AND purpose='ANALYTICS' ORDER BY version DESC LIMIT 1)c ON true
 LEFT JOIN LATERAL(SELECT status,effective_at FROM identity.account_deletion_requests WHERE identity_id=i.id AND status IN('SCHEDULED','COMPLETED') ORDER BY CASE status WHEN 'COMPLETED' THEN 0 ELSE 1 END,effective_at,id LIMIT 1)d ON true;
CREATE FUNCTION identity.telemetry_device_is_current(tenant text,region text,subject text,device text,at timestamptz) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT EXISTS(SELECT 1 FROM identity.sessions s JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id WHERE s.tenant_id=tenant AND s.country=region AND s.identity_id=subject AND s.device_id=device AND s.revoked_at IS NULL AND s.refresh_expires_at>at AND i.disabled_at IS NULL)
$$;
REVOKE ALL ON FUNCTION identity.telemetry_device_is_current(text,text,text,text,timestamptz) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_social_owner,planext4u_social_runtime,planext4u_commerce_runtime,planext4u_admin_runtime;
GRANT SELECT ON identity.telemetry_subject_authority TO planext4u_social_owner,planext4u_social_runtime,planext4u_commerce_runtime,planext4u_admin_runtime;
GRANT EXECUTE ON FUNCTION identity.telemetry_device_is_current(text,text,text,text,timestamptz) TO planext4u_social_owner,planext4u_social_runtime,planext4u_commerce_runtime;
GRANT EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) TO planext4u_social_owner,planext4u_social_runtime;
CREATE FUNCTION identity.telemetry_session_is_current(tenant text,region text,subject text,session text,device text,at timestamptz) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT EXISTS(SELECT 1 FROM identity.sessions s JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id WHERE s.id=session AND s.tenant_id=tenant AND s.country=region AND s.identity_id=subject AND s.device_id=device AND s.revoked_at IS NULL AND s.refresh_expires_at>at AND i.disabled_at IS NULL)
$$;
REVOKE ALL ON FUNCTION identity.telemetry_session_is_current(text,text,text,text,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.telemetry_session_is_current(text,text,text,text,text,timestamptz) TO planext4u_social_owner,planext4u_social_runtime;
CREATE FUNCTION identity.telemetry_event_authorized(tenant text,region text,subject text,session text,device_hash text,consent bigint,at timestamptz) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT EXISTS(SELECT 1 FROM identity.sessions s JOIN identity.telemetry_subject_authority i ON i.identity_id=s.identity_id AND i.tenant_id=s.tenant_id WHERE s.id=session AND s.tenant_id=tenant AND s.country=region AND s.identity_id=subject AND encode(sha256(convert_to(s.device_id,'UTF8')),'hex')=device_hash AND s.revoked_at IS NULL AND s.refresh_expires_at>at AND i.active AND i.analytics_allowed AND i.analytics_consent_version=consent AND i.deletion_status<>'COMPLETED' AND(i.deletion_effective_at IS NULL OR i.deletion_effective_at>at)) AND identity.participant_is_operational(tenant,region,subject)
$$;
REVOKE ALL ON FUNCTION identity.telemetry_event_authorized(text,text,text,text,text,bigint,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.telemetry_event_authorized(text,text,text,text,text,bigint,timestamptz) TO planext4u_social_owner,planext4u_social_runtime;
CREATE FUNCTION identity.lock_telemetry_privacy_mutation() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE subject text;tenant text;
BEGIN
 IF TG_TABLE_NAME='identities' THEN
 IF TG_OP='UPDATE' THEN IF NEW.id<>OLD.id OR NEW.tenant_id<>OLD.tenant_id THEN RAISE EXCEPTION 'telemetry identity scope is immutable';END IF;END IF;
 subject=OLD.id;tenant=OLD.tenant_id;
 ELSE
 IF TG_OP='UPDATE' THEN IF NEW.identity_id<>OLD.identity_id THEN RAISE EXCEPTION 'telemetry subject scope is immutable';END IF;
 IF TG_TABLE_NAME='sessions' THEN IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.id<>OLD.id THEN RAISE EXCEPTION 'telemetry session scope is immutable';END IF;END IF;END IF;
 IF TG_OP='INSERT' THEN subject=NEW.identity_id;ELSE subject=OLD.identity_id;END IF;
 SELECT i.tenant_id INTO tenant FROM identity.identities i WHERE i.id=subject;
 END IF;
 IF tenant IS NOT NULL THEN
  PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||tenant,0));
  PERFORM pg_advisory_xact_lock(hashtextextended('telemetry:'||tenant,0));
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER telemetry_role_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.identity_roles FOR EACH ROW EXECUTE FUNCTION identity.lock_telemetry_privacy_mutation();
CREATE TRIGGER telemetry_session_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.sessions FOR EACH ROW EXECUTE FUNCTION identity.lock_telemetry_privacy_mutation();
CREATE TRIGGER telemetry_consent_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.consent_evidence FOR EACH ROW EXECUTE FUNCTION identity.lock_telemetry_privacy_mutation();
CREATE TRIGGER telemetry_deletion_mutation BEFORE INSERT OR UPDATE OR DELETE ON identity.account_deletion_requests FOR EACH ROW EXECUTE FUNCTION identity.lock_telemetry_privacy_mutation();
CREATE TRIGGER telemetry_identity_mutation BEFORE UPDATE OR DELETE ON identity.identities FOR EACH ROW EXECUTE FUNCTION identity.lock_telemetry_privacy_mutation();
COMMENT ON VIEW identity.telemetry_subject_authority IS 'Narrow current analytics-consent and deletion authority. Callers compare effective deletion time with their authorization clock; no profile, device, consent text or deletion reason is exposed.';
RESET ROLE;
