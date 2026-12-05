SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.franchise_centers ADD COLUMN revision bigint NOT NULL DEFAULT 1 CHECK(revision>0), ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();
UPDATE fulfillment.franchise_centers SET updated_at=created_at;
GRANT UPDATE(radius_meters,revision,updated_at) ON fulfillment.franchise_centers TO planext4u_admin_runtime;
RESET ROLE;
