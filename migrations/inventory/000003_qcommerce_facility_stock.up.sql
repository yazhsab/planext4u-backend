SET ROLE planext4u_inventory_owner;
CREATE TABLE inventory.facilities (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 kind text NOT NULL CHECK(kind IN ('WAREHOUSE','MICRO_HUB')),parent_id uuid,parent_kind text NOT NULL DEFAULT 'WAREHOUSE' CHECK(parent_kind='WAREHOUSE'),
 revision bigint NOT NULL CHECK(revision>0),active boolean NOT NULL,snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),
 UNIQUE(tenant_id,country,id),UNIQUE(tenant_id,country,id,kind),
 CHECK((kind='WAREHOUSE' AND parent_id IS NULL) OR(kind='MICRO_HUB' AND parent_id IS NOT NULL)),
 FOREIGN KEY(tenant_id,country,parent_id,parent_kind) REFERENCES inventory.facilities(tenant_id,country,id,kind)
);
CREATE TABLE inventory.facility_stock (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,variant_id uuid NOT NULL,
 available_quantity integer NOT NULL CHECK(available_quantity>=0),revision bigint NOT NULL CHECK(revision>0),updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,facility_id,variant_id),
 FOREIGN KEY(tenant_id,country,facility_id) REFERENCES inventory.facilities(tenant_id,country,id)
);
CREATE UNIQUE INDEX inventory_reservation_scoped_id ON inventory.reservations(id,tenant_id,country);
CREATE TABLE inventory.facility_reservation_sources (
 reservation_id uuid PRIMARY KEY REFERENCES inventory.reservations(id),tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,
 FOREIGN KEY(tenant_id,country,facility_id) REFERENCES inventory.facilities(tenant_id,country,id),
 FOREIGN KEY(reservation_id,tenant_id,country) REFERENCES inventory.reservations(id,tenant_id,country)
);
CREATE TABLE inventory.facility_commands (
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL,
 action text NOT NULL,target_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,payload jsonb NOT NULL,created_at timestamptz NOT NULL,
 CHECK(requested_by<>approved_by)
);
CREATE TABLE inventory.facility_history (
 tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,revision bigint NOT NULL,snapshot jsonb NOT NULL,
 change_id text NOT NULL REFERENCES inventory.facility_commands(change_id) DEFERRABLE INITIALLY DEFERRED,created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,facility_id,revision)
);
CREATE TABLE inventory.facility_movements (
 change_id text PRIMARY KEY REFERENCES inventory.facility_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 tenant_id uuid NOT NULL,country char(2) NOT NULL,kind text NOT NULL CHECK(kind IN ('RECEIVE','TRANSFER')),
 reference text NOT NULL,UNIQUE(tenant_id,country,kind,reference)
);
CREATE TABLE inventory.facility_stock_ledger (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,
 variant_id uuid NOT NULL,delta integer NOT NULL CHECK(delta<>0),kind text NOT NULL CHECK(kind IN ('RECEIVE','TRANSFER_IN','TRANSFER_OUT','RESERVE','RELEASE','RESTOCK')),
 change_id text, reservation_id uuid,reference text NOT NULL,created_at timestamptz NOT NULL,
 FOREIGN KEY(tenant_id,country,facility_id,variant_id) REFERENCES inventory.facility_stock(tenant_id,country,facility_id,variant_id),
 FOREIGN KEY(change_id) REFERENCES inventory.facility_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(reservation_id) REFERENCES inventory.reservations(id),
 CHECK((kind IN('RECEIVE','TRANSFER_IN','TRANSFER_OUT'))=(change_id IS NOT NULL)),
 CHECK((kind IN('RESERVE','RELEASE','RESTOCK'))=(reservation_id IS NOT NULL)),
 CHECK((kind IN('RECEIVE','TRANSFER_IN','RELEASE','RESTOCK') AND delta>0) OR(kind IN('TRANSFER_OUT','RESERVE') AND delta<0))
);
CREATE INDEX facility_stock_balance ON inventory.facility_stock_ledger(tenant_id,country,facility_id,variant_id,id);
GRANT USAGE ON SCHEMA inventory TO planext4u_admin_runtime,planext4u_commerce_runtime;
GRANT USAGE ON SCHEMA inventory TO planext4u_fulfillment_runtime;
GRANT SELECT ON inventory.facilities TO planext4u_fulfillment_runtime;
GRANT SELECT ON inventory.facilities,inventory.facility_stock,inventory.facility_stock_ledger,inventory.facility_reservation_sources
 TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_inventory_runtime;
GRANT SELECT,INSERT ON inventory.facilities,inventory.facility_commands,inventory.facility_history,inventory.facility_movements TO planext4u_admin_runtime;
GRANT UPDATE(revision,active,snapshot) ON inventory.facilities TO planext4u_admin_runtime;
GRANT INSERT,UPDATE ON inventory.facility_stock TO planext4u_admin_runtime,planext4u_inventory_runtime;
GRANT INSERT ON inventory.facility_stock_ledger TO planext4u_admin_runtime,planext4u_inventory_runtime;
GRANT INSERT ON inventory.facility_reservation_sources TO planext4u_inventory_runtime;
GRANT USAGE,SELECT ON SEQUENCE inventory.facility_stock_ledger_id_seq TO planext4u_admin_runtime,planext4u_inventory_runtime;
COMMENT ON TABLE inventory.facility_stock IS 'Physical stock at a specific warehouse or micro hub. Disjoint from vendor-managed inventory.stock; transfer never creates stock.';
RESET ROLE;
