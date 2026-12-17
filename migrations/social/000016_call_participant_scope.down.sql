SET ROLE planext4u_social_owner;
DROP TRIGGER call_signal_participant ON social.call_signals;
DROP FUNCTION social.guard_signal_participant();
DROP TRIGGER call_initiator_participant ON social.call_sessions;
DROP FUNCTION social.guard_call_initiator_participant();
RESET ROLE;
