SET ROLE planext4u_notification_owner;

ALTER TABLE notification.deliveries
    ADD COLUMN resend_reference uuid,
    ADD COLUMN resend_sender_sha256 text,
    ADD CONSTRAINT notification_resend_dispatch_scope CHECK (
        (resend_reference IS NULL) = (resend_sender_sha256 IS NULL)
        AND (resend_reference IS NULL OR (
            channel = 'EMAIL' AND country = 'IN' AND resend_sender_sha256 ~ '^[0-9a-f]{64}$'
        ))
    );

CREATE UNIQUE INDEX notification_resend_dispatch_reference_idx
    ON notification.deliveries (resend_reference) WHERE resend_reference IS NOT NULL;
CREATE UNIQUE INDEX notification_resend_provider_message_idx
    ON notification.deliveries (provider_message_id)
    WHERE resend_reference IS NOT NULL AND provider_message_id IS NOT NULL;

CREATE TABLE notification.resend_receipts (
    event_id text PRIMARY KEY CHECK (event_id ~ '^msg_[A-Za-z0-9_-]{1,100}$'),
    delivery_id uuid NOT NULL REFERENCES notification.deliveries(id),
    tenant_id uuid NOT NULL,
    provider_message_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type IN (
        'email.sent','email.delivered','email.delivery_delayed','email.bounced',
        'email.complained','email.failed','email.suppressed'
    )),
    projected_status text NOT NULL CHECK (projected_status IN ('SENT','DELIVERED','FAILED')),
    disposition text NOT NULL CHECK (disposition IN ('APPLIED','RECORDED','CONFLICT')),
    occurred_at timestamptz NOT NULL,
    message_created_at timestamptz NOT NULL CHECK (message_created_at <= occurred_at)
);
CREATE INDEX notification_resend_receipt_delivery_idx
    ON notification.resend_receipts (delivery_id, occurred_at, event_id);

REVOKE ALL ON notification.resend_receipts FROM PUBLIC;
GRANT SELECT, INSERT ON notification.resend_receipts TO planext4u_notification_runtime;

RESET ROLE;
