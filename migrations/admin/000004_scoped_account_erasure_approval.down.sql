SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.scoped_account_erasure_approved(uuid,text,text,text,bigint,uuid,text);
DROP INDEX admin.scoped_account_erasure_approval_events;
RESET ROLE;
