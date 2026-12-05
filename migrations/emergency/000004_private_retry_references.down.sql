SET ROLE planext4u_emergency_owner;

-- An old binary needs complete response snapshots. Never regenerate sensitive
-- copies or discard a committed command to make that binary usable.
LOCK TABLE emergency.idempotency_records IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM emergency.idempotency_records) THEN
        RAISE EXCEPTION 'emergency retry history requires a reference-aware runtime';
    END IF;
END
$$;
ALTER TABLE emergency.idempotency_records
    DROP CONSTRAINT emergency_retry_payload_retired,
    DROP CONSTRAINT emergency_retry_reference_present,
    ALTER COLUMN response_payload DROP DEFAULT,
    DROP COLUMN resource_id;
ALTER TABLE emergency.requests DROP CONSTRAINT emergency_resolved_location_retired;

RESET ROLE;
