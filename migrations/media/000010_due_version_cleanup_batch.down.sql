BEGIN;
SET ROLE planext4u_media_owner;
REVOKE EXECUTE ON FUNCTION media.due_version_purge_candidates(text,integer)
 FROM planext4u_media_cleanup;
DROP FUNCTION media.due_version_purge_candidates(text,integer);
RESET ROLE;
COMMIT;
