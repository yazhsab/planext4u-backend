SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM fulfillment.franchise_retained_cost_authorities) THEN RAISE EXCEPTION 'retained-cost authorities require a compatible forward reader'; END IF; END $$;
DROP TABLE fulfillment.franchise_retained_replacements,fulfillment.franchise_retained_jobs,fulfillment.franchise_retained_cost_heads,fulfillment.franchise_retained_cost_authorities;
RESET ROLE;
