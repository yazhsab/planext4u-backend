SET ROLE planext4u_identity_owner;
DROP FUNCTION identity.participant_is_operational(text,text,text);
DROP VIEW identity.participant_status_history;
DROP VIEW identity.participant_operational_authority;
DROP TABLE identity.participant_commands;
DROP TABLE identity.participant_status_events;
DROP TABLE identity.participant_profiles;
RESET ROLE;
