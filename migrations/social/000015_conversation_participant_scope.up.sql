SET ROLE planext4u_social_owner;

-- Materialize the two immutable participants so ordinary validated foreign
-- keys protect their profile scope, including concurrent profile deletion.
ALTER TABLE social.conversations
 ADD COLUMN participant_one_identity_id uuid GENERATED ALWAYS AS (participant_ids[1]) STORED,
 ADD COLUMN participant_two_identity_id uuid GENERATED ALWAYS AS (participant_ids[2]) STORED;
ALTER TABLE social.conversations ADD CONSTRAINT conversation_distinct_participants
 CHECK (participant_one_identity_id IS NOT NULL
    AND participant_two_identity_id IS NOT NULL
    AND participant_one_identity_id <> participant_two_identity_id);
ALTER TABLE social.conversations ADD CONSTRAINT conversation_requester_is_participant
 CHECK (requested_by_identity_id = participant_one_identity_id
    OR requested_by_identity_id = participant_two_identity_id);
ALTER TABLE social.conversations ADD CONSTRAINT conversation_identity_scope_unique
 UNIQUE (id,tenant_id,country);
ALTER TABLE social.conversations ADD CONSTRAINT conversation_first_profile_scope_fk
 FOREIGN KEY (participant_one_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.conversations ADD CONSTRAINT conversation_second_profile_scope_fk
 FOREIGN KEY (participant_two_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);

-- Preserve the existing privacy fence and include the requester's ownership.
CREATE OR REPLACE FUNCTION social.guard_conversation_participants_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.id,NEW.tenant_id,NEW.country,NEW.participant_ids,NEW.requested_by_identity_id)
    IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.participant_ids,OLD.requested_by_identity_id) THEN
  RAISE EXCEPTION 'social conversation ownership is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;

ALTER TABLE social.direct_messages ADD CONSTRAINT message_sender_profile_scope_fk
 FOREIGN KEY (sender_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.direct_messages ADD CONSTRAINT message_conversation_scope_fk
 FOREIGN KEY (conversation_id,tenant_id,country)
 REFERENCES social.conversations(id,tenant_id,country) ON DELETE CASCADE;
ALTER TABLE social.call_sessions ADD CONSTRAINT call_initiator_profile_scope_fk
 FOREIGN KEY (initiator_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.call_sessions ADD CONSTRAINT call_conversation_scope_fk
 FOREIGN KEY (conversation_id,tenant_id,country)
 REFERENCES social.conversations(id,tenant_id,country) ON DELETE CASCADE;
ALTER TABLE social.call_sessions ADD CONSTRAINT call_identity_scope_unique
 UNIQUE (id,tenant_id,country);
ALTER TABLE social.call_signals ADD CONSTRAINT signal_call_scope_fk
 FOREIGN KEY (call_id,tenant_id,country)
 REFERENCES social.call_sessions(id,tenant_id,country) ON DELETE CASCADE;

CREATE FUNCTION social.guard_call_owner_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.id,NEW.tenant_id,NEW.country,NEW.conversation_id,
     NEW.initiator_identity_id,NEW.kind) IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.conversation_id,
     OLD.initiator_identity_id,OLD.kind) THEN
  RAISE EXCEPTION 'social call ownership is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER call_owner_immutable BEFORE UPDATE ON social.call_sessions
 FOR EACH ROW EXECUTE FUNCTION social.guard_call_owner_immutable();
REVOKE ALL ON FUNCTION social.guard_call_owner_immutable() FROM PUBLIC;

RESET ROLE;
