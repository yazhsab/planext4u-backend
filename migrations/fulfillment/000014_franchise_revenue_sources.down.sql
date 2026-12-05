SET ROLE planext4u_fulfillment_owner;
DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM fulfillment.franchise_costs WHERE source_kind<>'CATALOG')
 OR EXISTS(SELECT 1 FROM fulfillment.franchise_cost_history WHERE source_kind<>'CATALOG')
 OR EXISTS(SELECT 1 FROM fulfillment.franchise_source_claims WHERE source_kind<>'CATALOG') THEN
  RAISE EXCEPTION 'non-catalog franchise accounting must be reconciled before rollback';
 END IF;
END $$;
DROP TRIGGER franchise_source_update_guard ON fulfillment.franchise_costs;
DROP FUNCTION fulfillment.guard_franchise_source_update();
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_source_fk;
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_pkey;
ALTER TABLE fulfillment.franchise_costs DROP CONSTRAINT franchise_costs_pkey;
ALTER TABLE fulfillment.franchise_source_claims DROP CONSTRAINT franchise_source_claims_pkey;
ALTER TABLE fulfillment.franchise_costs ADD PRIMARY KEY(tenant_id,country,order_id);
ALTER TABLE fulfillment.franchise_cost_history ADD PRIMARY KEY(tenant_id,country,order_id,revision),
 ADD FOREIGN KEY(tenant_id,country,order_id) REFERENCES fulfillment.franchise_costs(tenant_id,country,order_id);
ALTER TABLE fulfillment.franchise_source_claims ADD PRIMARY KEY(tenant_id,country,order_id);
DROP INDEX fulfillment.franchise_cost_recent;
ALTER TABLE fulfillment.franchise_cost_history DROP COLUMN source_kind,DROP COLUMN revenue_minor,DROP COLUMN currency,DROP COLUMN recognized_at,DROP COLUMN source_snapshot;
ALTER TABLE fulfillment.franchise_costs DROP COLUMN source_kind,DROP COLUMN source_snapshot;
ALTER TABLE fulfillment.franchise_source_claims DROP COLUMN source_kind;
RESET ROLE;
