SET ROLE planext4u_notification_owner;

LOCK TABLE notification.deliveries, notification.resend_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM notification.resend_receipts)
        OR EXISTS (SELECT 1 FROM notification.deliveries WHERE resend_reference IS NOT NULL) THEN
        RAISE EXCEPTION 'notification downgrade would discard Resend receipt authority';
    END IF;
END $$;

DROP TABLE notification.resend_receipts;
DROP INDEX notification.notification_resend_provider_message_idx;
DROP INDEX notification.notification_resend_dispatch_reference_idx;
ALTER TABLE notification.deliveries
    DROP CONSTRAINT notification_resend_dispatch_scope,
    DROP COLUMN resend_sender_sha256,
    DROP COLUMN resend_reference;

RESET ROLE;
