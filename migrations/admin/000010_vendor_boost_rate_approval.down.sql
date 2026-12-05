SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.approved_vendor_boost_rate(uuid,text,uuid,text,uuid,uuid);
DROP INDEX admin.vendor_boost_rate_approval_events;
RESET ROLE;
