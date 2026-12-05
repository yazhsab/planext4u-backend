SET ROLE planext4u_admin_owner;
DROP FUNCTION admin.current_carrier_consignment_decision(uuid,text,uuid,text,uuid,uuid);
REVOKE USAGE ON SCHEMA admin FROM planext4u_ordering_owner;
DROP INDEX admin.carrier_consignment_decision_events;
RESET ROLE;
