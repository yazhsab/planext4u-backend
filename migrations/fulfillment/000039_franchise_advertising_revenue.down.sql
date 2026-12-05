SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM fulfillment.franchise_costs WHERE source_kind='ADVERTISING')
 OR EXISTS(SELECT 1 FROM fulfillment.franchise_cost_history WHERE source_kind='ADVERTISING')
 OR EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims WHERE source_kind='ADVERTISING') THEN
  RAISE EXCEPTION 'cannot remove advertising recognition after financial evidence; use roll-forward recovery';
 END IF;
END $$;
DROP VIEW fulfillment.franchise_advertising_contract;
ALTER TABLE fulfillment.franchise_costs DROP CONSTRAINT franchise_costs_source_kind_check;
ALTER TABLE fulfillment.franchise_costs ADD CONSTRAINT franchise_costs_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING'));
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_source_kind_check;
ALTER TABLE fulfillment.franchise_cost_history ADD CONSTRAINT franchise_cost_history_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING'));
ALTER TABLE fulfillment.franchise_source_claims DROP CONSTRAINT franchise_source_claims_source_kind_check;
ALTER TABLE fulfillment.franchise_source_claims ADD CONSTRAINT franchise_source_claims_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING'));
RESET ROLE;
