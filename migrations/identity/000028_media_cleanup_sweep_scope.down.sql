BEGIN;
SET ROLE planext4u_identity_owner;
REVOKE EXECUTE ON FUNCTION identity.privacy_media_due_cleanup_requests(integer,text)
 FROM planext4u_media_cleanup;
DROP FUNCTION identity.privacy_media_due_cleanup_requests(integer,text);
REVOKE USAGE ON SCHEMA identity FROM planext4u_media_cleanup;
RESET ROLE;
COMMIT;
