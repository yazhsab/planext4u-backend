SET ROLE planext4u_notification_owner;

LOCK TABLE notification.deliveries IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM notification.deliveries WHERE channel = 'EMAIL'
        AND status = 'SENDING' AND email_dispatched_at IS NOT NULL) THEN
        RAISE EXCEPTION 'notification downgrade requires resolution of active email dispatch';
    END IF;
END $$;

ALTER TABLE notification.deliveries
    DROP CONSTRAINT notification_delivery_claim_token_scope,
    DROP CONSTRAINT notification_email_dispatch_scope,
    DROP COLUMN claim_token,
    DROP COLUMN email_dispatched_at;

RESET ROLE;
