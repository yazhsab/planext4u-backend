BEGIN;
SET ROLE planext4u_media_owner;

-- Candidate discovery exposes only exact asset IDs to the separate cleanup
-- login. Every actual purge still repeats the due-policy/hold/reference/grant
-- checks while holding the request and asset locks through S3 verification.
CREATE FUNCTION media.due_version_purge_candidates(r text, max_assets integer)
RETURNS TABLE(asset_id uuid)
LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog,media AS $$
DECLARE scope record;
BEGIN
 IF session_user <> 'planext4u_media_cleanup_login'
    OR r IS NULL OR length(r) NOT BETWEEN 1 AND 128
    OR max_assets IS NULL OR max_assets NOT BETWEEN 1 AND 100 THEN
  RAISE EXCEPTION 'media cleanup batch scope is invalid' USING ERRCODE='23514';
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
  ORDER BY a.id LIMIT max_assets;
END $$;
REVOKE ALL ON FUNCTION media.due_version_purge_candidates(text,integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION media.due_version_purge_candidates(text,integer)
 TO planext4u_media_cleanup;

COMMENT ON FUNCTION media.due_version_purge_candidates(text,integer) IS
 'Bounded exact-owner candidate IDs only; PurgeDueAsset rechecks all authority and S3 state.';

RESET ROLE;
COMMIT;
