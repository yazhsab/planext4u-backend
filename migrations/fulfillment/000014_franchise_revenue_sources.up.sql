SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.franchise_costs
 ADD COLUMN source_kind text NOT NULL DEFAULT 'CATALOG' CHECK(source_kind IN ('CATALOG','FOOD','BOOKING')),
 ADD COLUMN source_snapshot jsonb CHECK(source_snapshot IS NULL OR jsonb_typeof(source_snapshot)='object');
ALTER TABLE fulfillment.franchise_cost_history
 ADD COLUMN source_kind text NOT NULL DEFAULT 'CATALOG' CHECK(source_kind IN ('CATALOG','FOOD','BOOKING')),
 ADD COLUMN revenue_minor bigint, ADD COLUMN currency char(3), ADD COLUMN recognized_at timestamptz,
 ADD COLUMN source_snapshot jsonb;
ALTER TABLE fulfillment.franchise_source_claims
 ADD COLUMN source_kind text NOT NULL DEFAULT 'CATALOG' CHECK(source_kind IN ('CATALOG','FOOD','BOOKING'));
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_tenant_id_country_order_id_fkey;
ALTER TABLE fulfillment.franchise_cost_history DROP CONSTRAINT franchise_cost_history_pkey;
ALTER TABLE fulfillment.franchise_costs DROP CONSTRAINT franchise_costs_pkey;
ALTER TABLE fulfillment.franchise_source_claims DROP CONSTRAINT franchise_source_claims_pkey;
ALTER TABLE fulfillment.franchise_costs ADD PRIMARY KEY(tenant_id,country,source_kind,order_id);
ALTER TABLE fulfillment.franchise_cost_history ADD PRIMARY KEY(tenant_id,country,source_kind,order_id,revision),
 ADD CONSTRAINT franchise_cost_history_source_fk FOREIGN KEY(tenant_id,country,source_kind,order_id) REFERENCES fulfillment.franchise_costs(tenant_id,country,source_kind,order_id);
ALTER TABLE fulfillment.franchise_source_claims ADD PRIMARY KEY(tenant_id,country,source_kind,order_id);
CREATE INDEX franchise_cost_recent ON fulfillment.franchise_costs(tenant_id,country,updated_at DESC,source_kind,order_id);
CREATE FUNCTION fulfillment.guard_franchise_source_update() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF NEW.source_kind<>COALESCE(NULLIF(current_setting('p4u.franchise_source_kind',true),''),'CATALOG') THEN
  RAISE EXCEPTION 'source-aware franchise writer required';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER franchise_source_update_guard BEFORE UPDATE ON fulfillment.franchise_costs
FOR EACH ROW EXECUTE FUNCTION fulfillment.guard_franchise_source_update();
GRANT UPDATE(revenue_minor,currency,recognized_at,source_snapshot) ON fulfillment.franchise_costs TO planext4u_admin_runtime;
COMMENT ON COLUMN fulfillment.franchise_costs.order_id IS 'External source UUID. source_kind distinguishes catalog orders, food orders and service bookings; legacy name is retained for paired rollout compatibility.';
COMMENT ON COLUMN fulfillment.franchise_costs.source_snapshot IS 'Verified immutable completion/payment/tender authority captured when costs were approved. NULL marks historical catalog records, never inferred historical tender facts.';
RESET ROLE;
