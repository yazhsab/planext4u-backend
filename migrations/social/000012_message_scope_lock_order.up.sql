SET ROLE planext4u_social_owner;

-- A sender inserts a message and then updates conversation.updated_at in the
-- same command. Two senders can each hold FOR SHARE from the old trigger and
-- deadlock while both try to upgrade that row lock. The existing immutable
-- conversation scope trigger and message foreign key provide the boundary;
-- this read therefore needs no explicit row lock.
CREATE OR REPLACE FUNCTION social.guard_direct_message_scope() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
DECLARE participants uuid[];
BEGIN
 IF TG_OP='UPDATE' AND
    (NEW.id,NEW.tenant_id,NEW.country,NEW.conversation_id,
     NEW.sender_identity_id,NEW.voice_media_job_id) IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.conversation_id,
     OLD.sender_identity_id,OLD.voice_media_job_id) THEN
  RAISE EXCEPTION 'message ownership is immutable' USING ERRCODE='23514';
 END IF;
 SELECT conversation.participant_ids INTO participants
 FROM social.conversations conversation
 WHERE conversation.id=NEW.conversation_id AND conversation.tenant_id=NEW.tenant_id
   AND conversation.country=NEW.country;
 IF participants IS NULL OR NOT NEW.sender_identity_id=ANY(participants) THEN
  RAISE EXCEPTION 'message conversation scope is invalid' USING ERRCODE='23514';
 END IF;
 IF NEW.voice_media_job_id IS NOT NULL AND NOT EXISTS(
  SELECT 1 FROM social.media_jobs job
  WHERE job.id=NEW.voice_media_job_id AND job.tenant_id=NEW.tenant_id
    AND job.country=NEW.country AND job.owner_identity_id=NEW.sender_identity_id
    AND job.kind='VOICE') THEN
  RAISE EXCEPTION 'message voice asset scope is invalid' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
RESET ROLE;
