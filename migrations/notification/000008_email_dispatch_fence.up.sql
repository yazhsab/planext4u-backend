SET ROLE planext4u_notification_owner;

ALTER TABLE notification.deliveries
    ADD COLUMN claim_token uuid,
    ADD COLUMN email_dispatched_at timestamptz;

-- Older releases did not distinguish network dispatch from a worker claim.
-- Treat pre-upgrade in-flight or automatically requeued email as ambiguous.
UPDATE notification.deliveries
SET email_dispatched_at = updated_at
WHERE channel = 'EMAIL' AND status = 'SENDING';

UPDATE notification.deliveries
SET status = 'FAILED',
    last_error_code = 'PROVIDER_RESULT_UNKNOWN',
    email_dispatched_at = updated_at
WHERE channel = 'EMAIL' AND status = 'QUEUED' AND last_error_code = 'DELIVERY_LEASE_EXPIRED';

ALTER TABLE notification.deliveries ADD CONSTRAINT notification_email_dispatch_scope
    CHECK (email_dispatched_at IS NULL OR (channel = 'EMAIL' AND status <> 'QUEUED'));
ALTER TABLE notification.deliveries ADD CONSTRAINT notification_delivery_claim_token_scope
    CHECK (claim_token IS NULL OR (status = 'SENDING' AND claim_until IS NOT NULL));

RESET ROLE;
