SET ROLE planext4u_social_owner;
DROP TRIGGER call_owner_immutable ON social.call_sessions;
DROP FUNCTION social.guard_call_owner_immutable();
ALTER TABLE social.call_signals DROP CONSTRAINT signal_call_scope_fk;
ALTER TABLE social.call_sessions DROP CONSTRAINT call_identity_scope_unique;
ALTER TABLE social.call_sessions DROP CONSTRAINT call_conversation_scope_fk;
ALTER TABLE social.call_sessions DROP CONSTRAINT call_initiator_profile_scope_fk;
ALTER TABLE social.direct_messages DROP CONSTRAINT message_conversation_scope_fk;
ALTER TABLE social.direct_messages DROP CONSTRAINT message_sender_profile_scope_fk;
CREATE OR REPLACE FUNCTION social.guard_conversation_participants_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF NEW.participant_ids IS DISTINCT FROM OLD.participant_ids
    OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
    OR NEW.country IS DISTINCT FROM OLD.country THEN
  RAISE EXCEPTION 'social conversation participants are immutable';
 END IF;
 RETURN NEW;
END $$;
ALTER TABLE social.conversations DROP CONSTRAINT conversation_second_profile_scope_fk;
ALTER TABLE social.conversations DROP CONSTRAINT conversation_first_profile_scope_fk;
ALTER TABLE social.conversations DROP CONSTRAINT conversation_identity_scope_unique;
ALTER TABLE social.conversations DROP CONSTRAINT conversation_requester_is_participant;
ALTER TABLE social.conversations DROP CONSTRAINT conversation_distinct_participants;
ALTER TABLE social.conversations DROP COLUMN participant_two_identity_id;
ALTER TABLE social.conversations DROP COLUMN participant_one_identity_id;
RESET ROLE;
