SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.franchise_costs DROP CONSTRAINT franchise_costs_source_kind_check;
ALTER TABLE fulfillment.franchise_costs ADD CONSTRAINT franchise_costs_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING','ADVERTISING'));
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_source_kind_check;
ALTER TABLE fulfillment.franchise_cost_history ADD CONSTRAINT franchise_cost_history_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING','ADVERTISING'));
ALTER TABLE fulfillment.franchise_source_claims DROP CONSTRAINT franchise_source_claims_source_kind_check;
ALTER TABLE fulfillment.franchise_source_claims ADD CONSTRAINT franchise_source_claims_source_kind_check CHECK(source_kind IN ('CATALOG','FOOD','BOOKING','ADVERTISING'));

-- Source projections retain their existing source ownership. This versioned
-- consumer contract has no cross-owner SQL dependency, so fresh installations
-- follow the established service migration order. The application checks both
-- this contract and the real source projection before using the new reader.
CREATE VIEW fulfillment.franchise_advertising_contract AS
SELECT 'advertising-geography-v1'::text AS recognition_version;
REVOKE ALL ON fulfillment.franchise_advertising_contract FROM PUBLIC;
GRANT SELECT ON fulfillment.franchise_advertising_contract TO planext4u_admin_runtime;
COMMENT ON VIEW fulfillment.franchise_advertising_contract IS
 'Paired franchise recognition of independently attributed net advertising cash. Incomplete or invalidated cash blocks period close and payouts. Supplier payouts use purchased sources only.';
RESET ROLE;
