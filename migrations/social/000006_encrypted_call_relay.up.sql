SET ROLE planext4u_social_owner;
ALTER TABLE social.call_sessions DROP CONSTRAINT call_sessions_status_check;
-- Historical digest-only signaling never established a peer connection.
UPDATE social.call_sessions SET status='ENDED' WHERE status='CONNECTED';
ALTER TABLE social.call_sessions ADD CONSTRAINT call_sessions_status_check CHECK (status IN ('RINGING','ANSWERED','CONNECTED','ENDED'));
ALTER TABLE social.call_sessions ADD COLUMN relay_receipts jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(relay_receipts)='object');
CREATE TABLE social.call_relay_messages (
 id uuid PRIMARY KEY, tenant_id uuid NOT NULL, country char(2) NOT NULL,
 call_id uuid NOT NULL REFERENCES social.call_sessions(id) ON DELETE CASCADE,
 sequence bigint NOT NULL CHECK (sequence BETWEEN 1 AND 256),
 sender_identity_id uuid NOT NULL, signal_type text NOT NULL CHECK (signal_type IN ('OFFER','ANSWER','ICE','END')),
 ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 28 AND 16412),
 payload_fingerprint char(64) NOT NULL, command_digest char(64) NOT NULL,
 created_at timestamptz NOT NULL, expires_at timestamptz NOT NULL,
 UNIQUE (call_id,sequence), UNIQUE (call_id,sender_identity_id,command_digest)
);
CREATE INDEX social_call_relay_expiry ON social.call_relay_messages (expires_at);
GRANT SELECT,INSERT,DELETE ON social.call_relay_messages TO planext4u_social_runtime;
COMMENT ON TABLE social.call_relay_messages IS 'Short-lived AES-GCM encrypted peer signaling; no plaintext SDP, ICE credentials or client command keys. Ciphertexts expire after at most two minutes.';
RESET ROLE;
