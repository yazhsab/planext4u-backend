SET ROLE planext4u_local_verticals_owner;
DO $$ BEGIN
    IF EXISTS(SELECT 1 FROM local_verticals.owner_verification_sessions)
        OR EXISTS(SELECT 1 FROM local_verticals.owner_verifications WHERE status='EXPIRED' OR verified_by_identity_id IS NULL)
    THEN RAISE EXCEPTION 'hosted owner-verification history requires an explicit cutover before rollback'; END IF;
END $$;
ALTER TABLE local_verticals.owner_verifications DROP CONSTRAINT owner_verifications_status_check;
ALTER TABLE local_verticals.owner_verifications ADD CONSTRAINT owner_verifications_status_check CHECK (status IN ('VERIFIED','REVOKED'));
ALTER TABLE local_verticals.owner_verifications ALTER COLUMN verified_by_identity_id SET NOT NULL;
ALTER TABLE local_verticals.owner_verifications DROP COLUMN provider_session_id,DROP COLUMN valid_until;
DROP TABLE local_verticals.owner_verification_events;
DROP TABLE local_verticals.owner_verification_sessions;
RESET ROLE;
