SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.approved_order_email_template(uuid,text,text,uuid,uuid);
DROP INDEX admin.order_email_template_approval_events;
RESET ROLE;
