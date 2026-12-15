SET ROLE planext4u_social_owner;

-- The social service already checks these links before writing. Keep the
-- persisted privacy boundary intact if a future command misses that check.
CREATE FUNCTION social.guard_media_job_owner_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_identity_id,NEW.kind)
    IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_identity_id,OLD.kind) THEN
  RAISE EXCEPTION 'social media ownership is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER media_job_owner_immutable BEFORE UPDATE ON social.media_jobs
 FOR EACH ROW EXECUTE FUNCTION social.guard_media_job_owner_immutable();
REVOKE ALL ON FUNCTION social.guard_media_job_owner_immutable() FROM PUBLIC;

CREATE FUNCTION social.guard_direct_message_scope() RETURNS trigger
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
   AND conversation.country=NEW.country FOR SHARE;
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
CREATE TRIGGER direct_message_scope_guard BEFORE INSERT OR UPDATE ON social.direct_messages
 FOR EACH ROW EXECUTE FUNCTION social.guard_direct_message_scope();
REVOKE ALL ON FUNCTION social.guard_direct_message_scope() FROM PUBLIC;

CREATE FUNCTION social.guard_ephemeral_content_scope() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF TG_OP='UPDATE' AND
    (NEW.id,NEW.tenant_id,NEW.country,NEW.author_identity_id,NEW.media_job_id,NEW.kind)
    IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.author_identity_id,OLD.media_job_id,OLD.kind) THEN
  RAISE EXCEPTION 'ephemeral ownership is immutable' USING ERRCODE='23514';
 END IF;
 IF NOT EXISTS(
  SELECT 1 FROM social.media_jobs job
  WHERE job.id=NEW.media_job_id AND job.tenant_id=NEW.tenant_id
    AND job.country=NEW.country AND job.owner_identity_id=NEW.author_identity_id) THEN
  RAISE EXCEPTION 'ephemeral media scope is invalid' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER ephemeral_content_scope_guard BEFORE INSERT OR UPDATE ON social.ephemeral_content
 FOR EACH ROW EXECUTE FUNCTION social.guard_ephemeral_content_scope();
REVOKE ALL ON FUNCTION social.guard_ephemeral_content_scope() FROM PUBLIC;

RESET ROLE;
