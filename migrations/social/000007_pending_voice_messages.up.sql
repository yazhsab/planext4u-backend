SET ROLE planext4u_social_owner;
ALTER TABLE social.direct_messages DROP CONSTRAINT direct_messages_status_check;
ALTER TABLE social.direct_messages ADD CONSTRAINT direct_messages_status_check CHECK (status IN ('DELIVERED','READ','REMOVED','PENDING_REVIEW'));
CREATE INDEX social_pending_voice_messages_idx ON social.direct_messages(voice_media_job_id) WHERE status='PENDING_REVIEW';
RESET ROLE;
