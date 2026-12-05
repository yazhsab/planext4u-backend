SET ROLE planext4u_fulfillment_owner;
DROP TABLE fulfillment.franchise_cost_history;
ALTER TABLE fulfillment.franchise_costs DROP COLUMN revision, DROP COLUMN updated_at;
RESET ROLE;
