BEGIN;
SET ROLE planext4u_media_owner;

-- Skip known retained or still-authorized assets so one permanently blocked
-- candidate does not starve other due assets. This is only a read prefilter;
-- prepare_due_version_purge repeats all checks under locks before S3 access.
CREATE OR REPLACE FUNCTION media.due_version_purge_candidates(r text, max_assets integer)
RETURNS TABLE(asset_id uuid)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,media AS $$
DECLARE scope record;
BEGIN
 IF session_user <> 'planext4u_media_cleanup_login'
    OR current_setting('role',true) IS DISTINCT FROM 'planext4u_media_cleanup'
    OR r IS NULL OR length(r) NOT BETWEEN 1 AND 128
    OR max_assets IS NULL OR max_assets NOT BETWEEN 1 AND 100 THEN
  RAISE EXCEPTION 'media cleanup batch scope is invalid' USING ERRCODE='23514';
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
  RAISE EXCEPTION 'media cleanup login privileges are unsafe' USING ERRCODE='23514';
 END IF;
 SELECT * INTO scope FROM identity.privacy_media_erasure_country_scope(r);
 IF scope.tenant_id IS NULL OR scope.subject_id IS NULL OR scope.country IS NULL
    OR scope.policy_version IS NULL
    OR NOT pg_catalog.pg_input_is_valid(scope.tenant_id,'uuid') THEN
  RAISE EXCEPTION 'media due owner scope unavailable' USING ERRCODE='23514';
 END IF;
 RETURN QUERY
  SELECT a.id FROM media.assets a
  JOIN media.object_purge_state s ON s.asset_id=a.id
  WHERE a.tenant_id=scope.tenant_id::uuid
    AND a.country=scope.country::char(2)
    AND a.owner_id=scope.subject_id
    AND a.lifecycle_state='DELETED'
    AND a.purpose IN ('IDENTITY_DOCUMENT','AVATAR')
    AND s.purged_at IS NULL
    AND EXISTS(SELECT 1 FROM media.upload_sessions g WHERE g.asset_id=a.id)
    AND NOT EXISTS(SELECT 1 FROM media.upload_sessions g
      WHERE g.asset_id=a.id
        AND (g.grant_provenance<>'AWS_SIGV4_IF_NONE_MATCH'
             OR g.grant_valid_until IS NULL
             OR g.grant_valid_until>clock_timestamp()-interval '5 minutes'))
    AND NOT EXISTS(SELECT 1 FROM media.identity_evidence_claims claim
                   WHERE claim.asset_id=a.id)
    AND (a.purpose='AVATAR' OR
      (NOT supply.private_identity_evidence_referenced(a.tenant_id,a.country,a.owner_id,a.id)
       AND NOT fulfillment.private_identity_evidence_referenced(a.tenant_id,a.country,a.owner_id,a.id)))
  ORDER BY a.id LIMIT max_assets;
END $$;

RESET ROLE;
COMMIT;
