SET ROLE planext4u_emergency_owner;

-- Keep prior fingerprints and keys so retrying a pre-upgrade command cannot
-- create a second request, assignment, transition, or message.
ALTER TABLE emergency.idempotency_records ADD COLUMN resource_id uuid;
UPDATE emergency.idempotency_records
SET resource_id = (response_payload->>'id')::uuid, response_payload = '{}'::jsonb;
-- Keep the old column empty while preserving an additive upgrade.
-- Fail closed if any writer attempts to persist a response snapshot.
ALTER TABLE emergency.idempotency_records
    ADD CONSTRAINT emergency_retry_reference_present CHECK (resource_id IS NOT NULL),
    ALTER COLUMN response_payload SET DEFAULT '{}'::jsonb,
    ADD CONSTRAINT emergency_retry_payload_retired CHECK (response_payload = '{}'::jsonb);

-- Retire location storage that an earlier writer might have reopened.
UPDATE emergency.requests
SET location_consent=false, encrypted_location=NULL, location_captured_at=NULL
WHERE status='RESOLVED'
  AND (location_consent OR encrypted_location IS NOT NULL OR location_captured_at IS NOT NULL);
ALTER TABLE emergency.requests ADD CONSTRAINT emergency_resolved_location_retired
    CHECK (status<>'RESOLVED' OR (NOT location_consent AND encrypted_location IS NULL AND location_captured_at IS NULL));

RESET ROLE;
