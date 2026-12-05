SET ROLE planext4u_identity_owner;
CREATE FUNCTION identity.classified_subject_is_active(tenant text,region text,subject text) RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT region IN('IN','NG') AND EXISTS(SELECT 1 FROM identity.identities i WHERE i.tenant_id=tenant AND i.id=subject AND i.disabled_at IS NULL
 AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())))
$$;
REVOKE ALL ON FUNCTION identity.classified_subject_is_active(text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text) TO planext4u_local_verticals_runtime;
CREATE VIEW identity.classified_business_authority AS
 SELECT p.tenant_id,p.country,p.identity_id,p.status,true AS operational_allowed
 FROM identity.participant_profiles p JOIN identity.identities i ON i.id=p.identity_id AND i.tenant_id=p.tenant_id
 WHERE p.status='ONLINE' AND i.disabled_at IS NULL
 AND EXISTS(SELECT 1 FROM identity.identity_roles r WHERE r.identity_id=i.id AND r.role='VENDOR')
 AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp()));
GRANT SELECT ON identity.classified_business_authority TO planext4u_local_verticals_runtime;
RESET ROLE;
