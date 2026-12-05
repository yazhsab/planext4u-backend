SET ROLE planext4u_notification_owner;

DROP FUNCTION notification.admin_order_email_receipts(uuid,text,uuid,text,integer);
DROP FUNCTION notification.admin_order_email_deliveries(uuid,text,uuid,uuid,text,uuid,integer);
DROP INDEX notification.notification_order_email_review_idx;

RESET ROLE;
