BEGIN;
SET ROLE planext4u_identity_owner;

-- Discovery returns request IDs only. Each media asset still takes the exact
-- locked due-policy/hold scope immediately before any object-store operation.
CREATE FUNCTION identity.privacy_media_due_cleanup_requests(max_requests integer, after_request text)
RETURNS TABLE(request_id text)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,identity AS $$
BEGIN
 IF session_user <> 'planext4u_media_cleanup_login'
    OR current_setting('role',true) IS DISTINCT FROM 'planext4u_media_cleanup'
    OR max_requests IS NULL OR max_requests NOT BETWEEN 1 AND 25
    OR after_request IS NULL OR length(after_request)>128
    OR (after_request<>'' AND after_request !~ '^[A-Za-z0-9._:-]+$') THEN
  RAISE EXCEPTION 'media cleanup sweep scope is invalid' USING ERRCODE='23514';
 END IF;
 IF NOT EXISTS (
   SELECT 1 FROM pg_catalog.pg_roles login
   WHERE login.rolname=session_user AND login.rolcanlogin
     AND NOT login.rolsuper AND NOT login.rolcreaterole
     AND NOT login.rolcreatedb AND NOT login.rolreplication
     AND NOT login.rolbypassrls
     AND NOT EXISTS (
       SELECT 1 FROM pg_catalog.pg_auth_members membership
       JOIN pg_catalog.pg_roles granted ON granted.oid=membership.roleid
       WHERE (membership.member=login.oid AND granted.rolname<>'planext4u_media_cleanup')
          OR membership.member=(SELECT oid FROM pg_catalog.pg_roles
                                WHERE rolname='planext4u_media_cleanup')
     )
 ) THEN
  RAISE EXCEPTION 'media cleanup sweep login privileges are unsafe' USING ERRCODE='23514';
 END IF;
 RETURN QUERY
  SELECT d.id FROM identity.account_deletion_requests d
  JOIN identity.identities i ON i.id=d.identity_id
  JOIN identity.deletion_owner_tasks task ON task.request_id=d.id
    AND task.owner='media' AND task.status='READY'
  JOIN identity.deletion_country_policies policy
    ON policy.tenant_id=i.tenant_id AND policy.country=d.country
   AND policy.owner='media'
  WHERE d.status='SCHEDULED' AND d.country IS NOT NULL
    AND (after_request='' OR d.id>after_request)
    AND d.effective_at<=clock_timestamp()
    AND d.effective_at+policy.retention_interval<=clock_timestamp()
    AND NOT EXISTS(SELECT 1 FROM identity.deletion_legal_holds h
                   WHERE h.request_id=d.id AND h.released_at IS NULL)
  ORDER BY d.id LIMIT max_requests;
END $$;
REVOKE ALL ON FUNCTION identity.privacy_media_due_cleanup_requests(integer,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_media_cleanup;
GRANT EXECUTE ON FUNCTION identity.privacy_media_due_cleanup_requests(integer,text)
 TO planext4u_media_cleanup;

COMMENT ON FUNCTION identity.privacy_media_due_cleanup_requests(integer,text) IS
 'Cursor-paged due media request IDs for the dedicated cleanup login; each physical purge rechecks current locked scope.';

RESET ROLE;
COMMIT;
