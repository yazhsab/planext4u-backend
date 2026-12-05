SET ROLE planext4u_notification_owner;

LOCK TABLE notification.order_email_publications IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM notification.order_email_publications) THEN
        RAISE EXCEPTION 'notification downgrade would discard approved order email template authority';
    END IF;
END $$;

DROP FUNCTION notification.admin_order_confirmation_versions(uuid,text,bigint,integer);
DROP FUNCTION notification.publish_order_confirmation(uuid,text,text,uuid,uuid);
DROP TABLE notification.order_email_publications;

RESET ROLE;
