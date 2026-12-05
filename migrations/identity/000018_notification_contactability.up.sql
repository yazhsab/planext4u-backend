SET ROLE planext4u_identity_owner;
-- Separate from sessions, roles, participant status and historical money.
CREATE FUNCTION identity.notification_subject_is_contactable(tenant text,region text,subject text)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 IF current_setting('transaction_isolation')<>'read committed'
    OR region IS NULL OR region NOT IN('IN','NG')
    OR tenant IS NULL OR subject IS NULL THEN RETURN false; END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||tenant,0));
 RETURN EXISTS(SELECT 1 FROM identity.identities i
  WHERE i.id=subject AND i.tenant_id=tenant AND i.disabled_at IS NULL
   AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d
    WHERE d.identity_id=i.id AND(d.status='COMPLETED'
     OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp())));
END $$;
REVOKE ALL ON FUNCTION identity.notification_subject_is_contactable(text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.notification_subject_is_contactable(text,text,text) TO planext4u_notification_runtime;
COMMENT ON FUNCTION identity.notification_subject_is_contactable(text,text,text) IS 'Current notification admission including SECURITY; no session/role/operational-status requirement. Supported country scopes notification data; account deletion is identity-global. Already-started provider work cannot be recalled.';
RESET ROLE;
