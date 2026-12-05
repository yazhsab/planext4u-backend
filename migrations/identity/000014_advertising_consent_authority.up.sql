SET ROLE planext4u_identity_owner;
ALTER TABLE identity.consent_evidence DROP CONSTRAINT consent_evidence_purpose_allowed;
ALTER TABLE identity.consent_evidence ADD CONSTRAINT consent_evidence_purpose_allowed CHECK(purpose IN('ANALYTICS','ADVERTISING','MARKETING','LOCATION_SERVICEABILITY','LOCATION_DELIVERY','TERMS_OF_SERVICE','PRIVACY_POLICY'));
CREATE VIEW identity.advertising_subject_authority AS
 SELECT i.tenant_id,i.id identity_id,
 i.disabled_at IS NULL AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())) active,
 COALESCE(a.granted,false) advertising_allowed,COALESCE(a.version,0) advertising_consent_version,COALESCE(a.policy_version,'') advertising_policy_version,
 COALESCE(n.granted,false) analytics_allowed,COALESCE(n.version,0) analytics_consent_version,COALESCE(n.policy_version,'') analytics_policy_version
 FROM identity.identities i
 LEFT JOIN LATERAL(SELECT granted,version,policy_version FROM identity.consent_evidence WHERE identity_id=i.id AND purpose='ADVERTISING' ORDER BY version DESC LIMIT 1)a ON true
 LEFT JOIN LATERAL(SELECT granted,version,policy_version FROM identity.consent_evidence WHERE identity_id=i.id AND purpose='ANALYTICS' ORDER BY version DESC LIMIT 1)n ON true;
REVOKE ALL ON identity.advertising_subject_authority FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_commerce_runtime,planext4u_admin_runtime;
GRANT SELECT ON identity.advertising_subject_authority TO planext4u_commerce_runtime,planext4u_admin_runtime;
CREATE FUNCTION identity.advertising_session_allowed(tenant text,region text,subject text,session_ref text)RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT EXISTS(SELECT 1 FROM identity.sessions s JOIN identity.identities i ON i.id=s.identity_id AND i.tenant_id=s.tenant_id WHERE s.id=session_ref AND s.tenant_id=tenant AND s.country=region AND s.identity_id=subject AND s.revoked_at IS NULL AND s.refresh_expires_at>clock_timestamp() AND i.disabled_at IS NULL AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='CUSTOMER')AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())))
$$;
REVOKE ALL ON FUNCTION identity.advertising_session_allowed(text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.advertising_session_allowed(text,text,text,text) TO planext4u_commerce_runtime;
COMMENT ON VIEW identity.advertising_subject_authority IS 'Global optional consent evidence only; selected country is bound separately to a published country placement and explicit consent policy versions. Active uses database-clock effective deletion. No contacts, sessions or devices are exposed.';
RESET ROLE;
