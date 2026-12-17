SET ROLE planext4u_social_owner;

-- Keep the historical audit and trigger installation in one transaction.
LOCK TABLE social.conversations,social.call_sessions,social.call_signals
 IN SHARE ROW EXCLUSIVE MODE;
DO $$
BEGIN
 IF EXISTS(
  SELECT 1 FROM social.call_sessions session
  JOIN social.conversations conversation ON conversation.id=session.conversation_id
  WHERE session.initiator_identity_id <> ALL(conversation.participant_ids)
 ) OR EXISTS(
  SELECT 1 FROM social.call_signals signal
  JOIN social.call_sessions session ON session.id=signal.call_id
  JOIN social.conversations conversation ON conversation.id=session.conversation_id
  WHERE signal.sender_identity_id <> ALL(conversation.participant_ids)
 ) THEN
  RAISE EXCEPTION 'existing social call actor is not a conversation participant'
   USING ERRCODE='23514';
 END IF;
END $$;

-- Participant scope is immutable on the conversation, and the composite
-- foreign key already protects the call's tenant/country link. Plain reads
-- avoid an unnecessary lock upgrade during call state changes.
CREATE FUNCTION social.guard_call_initiator_participant() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF NOT EXISTS(
  SELECT 1 FROM social.conversations conversation
  WHERE conversation.id=NEW.conversation_id
    AND conversation.tenant_id=NEW.tenant_id AND conversation.country=NEW.country
    AND NEW.initiator_identity_id=ANY(conversation.participant_ids)
 ) THEN
  RAISE EXCEPTION 'call initiator is not a conversation participant'
   USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER call_initiator_participant BEFORE INSERT ON social.call_sessions
 FOR EACH ROW EXECUTE FUNCTION social.guard_call_initiator_participant();
REVOKE ALL ON FUNCTION social.guard_call_initiator_participant() FROM PUBLIC;

CREATE FUNCTION social.guard_signal_participant() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF TG_OP='UPDATE' AND
    (NEW.sequence_id,NEW.tenant_id,NEW.country,NEW.call_id,
     NEW.sender_identity_id,NEW.signal_type,NEW.payload_digest,NEW.created_at)
    IS DISTINCT FROM
    (OLD.sequence_id,OLD.tenant_id,OLD.country,OLD.call_id,
     OLD.sender_identity_id,OLD.signal_type,OLD.payload_digest,OLD.created_at) THEN
  RAISE EXCEPTION 'call signal evidence is immutable' USING ERRCODE='23514';
 END IF;
 IF NOT EXISTS(
  SELECT 1 FROM social.call_sessions session
  JOIN social.conversations conversation ON conversation.id=session.conversation_id
  WHERE session.id=NEW.call_id AND session.tenant_id=NEW.tenant_id
    AND session.country=NEW.country
    AND NEW.sender_identity_id=ANY(conversation.participant_ids)
 ) THEN
  RAISE EXCEPTION 'call signal sender is not a conversation participant'
   USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER call_signal_participant BEFORE INSERT OR UPDATE ON social.call_signals
 FOR EACH ROW EXECUTE FUNCTION social.guard_signal_participant();
REVOKE ALL ON FUNCTION social.guard_signal_participant() FROM PUBLIC;

RESET ROLE;
