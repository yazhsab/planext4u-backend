SET ROLE planext4u_social_owner;
DROP TABLE social.call_relay_messages;
ALTER TABLE social.call_sessions DROP COLUMN relay_receipts;
ALTER TABLE social.call_sessions DROP CONSTRAINT call_sessions_status_check;
-- ANSWERED is signaling acceptance, never a proof of a connected media transport.
UPDATE social.call_sessions SET status='ENDED' WHERE status='ANSWERED';
ALTER TABLE social.call_sessions ADD CONSTRAINT call_sessions_status_check CHECK (status IN ('RINGING','CONNECTED','ENDED'));
RESET ROLE;
