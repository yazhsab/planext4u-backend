SET ROLE planext4u_fulfillment_owner;

ALTER TABLE fulfillment.duty_sessions
    ADD CONSTRAINT duty_sessions_exact_scope_key UNIQUE (id, tenant_id, country, rider_identity_id);

-- Existing captures do not prove which duty authorized their collection.
-- Preserve the retained row and sequence without assigning a session to it.
ALTER TABLE fulfillment.scoped_rider_locations
    ADD COLUMN duty_session_id uuid,
    ADD CONSTRAINT scoped_rider_location_exact_duty_fk
        FOREIGN KEY (duty_session_id, tenant_id, country, rider_identity_id)
        REFERENCES fulfillment.duty_sessions (id, tenant_id, country, rider_identity_id),
    ADD CONSTRAINT scoped_rider_location_duty_capture_check
        CHECK (duty_session_id IS NULL OR captured_at IS NOT NULL);

CREATE VIEW fulfillment.operational_rider_locations AS
SELECT l.*
FROM fulfillment.scoped_rider_locations l
JOIN fulfillment.duty_sessions d
    ON d.id=l.duty_session_id AND d.tenant_id=l.tenant_id AND d.country=l.country
    AND d.rider_identity_id=l.rider_identity_id AND d.status='ACTIVE'
JOIN fulfillment.rider_profiles p
    ON p.tenant_id=l.tenant_id AND p.country=l.country
    AND p.rider_identity_id=l.rider_identity_id AND p.status='APPROVED'
WHERE l.captured_at >= d.started_at;

REVOKE ALL ON fulfillment.operational_rider_locations FROM PUBLIC;
GRANT SELECT ON fulfillment.operational_rider_locations TO planext4u_fulfillment_runtime;
RESET ROLE;
