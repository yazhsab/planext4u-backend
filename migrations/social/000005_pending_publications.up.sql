SET ROLE planext4u_social_owner;
ALTER TABLE social.ephemeral_content DROP CONSTRAINT ephemeral_content_status_check;
ALTER TABLE social.ephemeral_content ADD CONSTRAINT ephemeral_content_status_check CHECK (status IN ('PENDING_REVIEW','PUBLISHED','EXPIRED','TOMBSTONED'));
RESET ROLE;
