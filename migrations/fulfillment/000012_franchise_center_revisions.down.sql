SET ROLE planext4u_fulfillment_owner;
REVOKE UPDATE(radius_meters,revision,updated_at) ON fulfillment.franchise_centers FROM planext4u_admin_runtime;
ALTER TABLE fulfillment.franchise_centers DROP COLUMN revision,DROP COLUMN updated_at;
RESET ROLE;
