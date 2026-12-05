SET ROLE planext4u_social_owner;
-- Fail if unresolved drafts exist rather than silently discarding them.
ALTER TABLE social.ephemeral_content DROP CONSTRAINT ephemeral_content_status_check;
ALTER TABLE social.ephemeral_content ADD CONSTRAINT ephemeral_content_status_check CHECK (status IN ('PUBLISHED','EXPIRED','TOMBSTONED'));
RESET ROLE;
