SET ROLE planext4u_social_owner;
DO $$ BEGIN IF EXISTS (SELECT 1 FROM social.direct_messages WHERE status='PENDING_REVIEW') THEN RAISE EXCEPTION 'pending voice messages require moderation before rollback'; END IF; END $$;
DROP INDEX social.social_pending_voice_messages_idx;
ALTER TABLE social.direct_messages DROP CONSTRAINT direct_messages_status_check;
ALTER TABLE social.direct_messages ADD CONSTRAINT direct_messages_status_check CHECK (status IN ('DELIVERED','READ','REMOVED'));
RESET ROLE;
