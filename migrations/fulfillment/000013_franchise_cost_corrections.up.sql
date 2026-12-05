SET ROLE planext4u_fulfillment_owner;
ALTER TABLE fulfillment.franchise_costs
 ADD COLUMN revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),
 ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();
UPDATE fulfillment.franchise_costs SET updated_at=created_at;
CREATE TABLE fulfillment.franchise_cost_history (
 tenant_id uuid NOT NULL, country char(2) NOT NULL, order_id uuid NOT NULL,
 revision bigint NOT NULL CHECK(revision>0), micro_center_id uuid NOT NULL,
 costs jsonb NOT NULL, evidence_reference text NOT NULL,
 superseded_at timestamptz NOT NULL, change_id text NOT NULL,
 PRIMARY KEY(tenant_id,country,order_id,revision),
 FOREIGN KEY(tenant_id,country,order_id) REFERENCES fulfillment.franchise_costs(tenant_id,country,order_id),
 FOREIGN KEY(change_id) REFERENCES fulfillment.franchise_commands(change_id) DEFERRABLE INITIALLY DEFERRED
);
GRANT SELECT,INSERT ON fulfillment.franchise_cost_history TO planext4u_admin_runtime;
GRANT UPDATE(micro_center_id,costs,evidence_reference,revision,updated_at)
 ON fulfillment.franchise_costs TO planext4u_admin_runtime;
RESET ROLE;
