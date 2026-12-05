SET ROLE planext4u_inventory_owner;
ALTER TABLE inventory.facility_stock_ledger DROP CONSTRAINT facility_stock_ledger_kind_check;
ALTER TABLE inventory.facility_stock_ledger DROP CONSTRAINT facility_stock_ledger_check;
ALTER TABLE inventory.facility_stock_ledger DROP CONSTRAINT facility_stock_ledger_check2;
ALTER TABLE inventory.facility_stock_ledger ADD CONSTRAINT facility_stock_ledger_kind_check CHECK(kind IN('RECEIVE','TRANSFER_IN','TRANSFER_OUT','RESERVE','RELEASE','RESTOCK','COUNT_ADJUSTMENT'));
ALTER TABLE inventory.facility_stock_ledger ADD CONSTRAINT facility_stock_ledger_change_authority_check CHECK((kind IN('RECEIVE','TRANSFER_IN','TRANSFER_OUT','COUNT_ADJUSTMENT'))=(change_id IS NOT NULL));
ALTER TABLE inventory.facility_stock_ledger ADD CONSTRAINT facility_stock_ledger_sign_check CHECK((kind IN('RECEIVE','TRANSFER_IN','RELEASE','RESTOCK') AND delta>0) OR(kind IN('TRANSFER_OUT','RESERVE') AND delta<0) OR(kind='COUNT_ADJUSTMENT' AND delta<>0));
CREATE TABLE inventory.facility_cycle_counts(
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,change_id text NOT NULL UNIQUE REFERENCES inventory.facility_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,reference text NOT NULL,evidence_reference text NOT NULL,
 count_scope text NOT NULL CHECK(count_scope='UNALLOCATED_SHELF'),expected_facility_revision bigint NOT NULL CHECK(expected_facility_revision>0),
 observed_at timestamptz NOT NULL,created_at timestamptz NOT NULL CHECK(observed_at<=created_at),
 UNIQUE(tenant_id,country,reference),UNIQUE(change_id,tenant_id,country,facility_id),
 FOREIGN KEY(tenant_id,country,facility_id) REFERENCES inventory.facilities(tenant_id,country,id)
);
CREATE TABLE inventory.facility_cycle_count_lines(
 change_id text NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL,facility_id uuid NOT NULL,variant_id uuid NOT NULL,
 expected_revision bigint NOT NULL CHECK(expected_revision>0),result_revision bigint NOT NULL CHECK(result_revision=expected_revision+1),
 previous_quantity integer NOT NULL CHECK(previous_quantity>=0),counted_quantity integer NOT NULL CHECK(counted_quantity>=0),
 delta integer GENERATED ALWAYS AS(counted_quantity-previous_quantity) STORED,
 journal_id bigint UNIQUE REFERENCES inventory.facility_stock_ledger(id),
 PRIMARY KEY(change_id,variant_id),CHECK((previous_quantity=counted_quantity)=(journal_id IS NULL)),
 FOREIGN KEY(change_id,tenant_id,country,facility_id) REFERENCES inventory.facility_cycle_counts(change_id,tenant_id,country,facility_id),
 FOREIGN KEY(tenant_id,country,facility_id,variant_id) REFERENCES inventory.facility_stock(tenant_id,country,facility_id,variant_id)
);
GRANT SELECT,INSERT ON inventory.facility_cycle_counts,inventory.facility_cycle_count_lines TO planext4u_admin_runtime;
GRANT USAGE,SELECT ON SEQUENCE inventory.facility_cycle_counts_id_seq TO planext4u_admin_runtime;
COMMENT ON TABLE inventory.facility_cycle_counts IS 'Independently reviewed physical count of segregated, unallocated shelf stock only. Reserved/committed customer custody is excluded and never overwritten. Existing ledger corruption blocks counts; this is not a repair command.';
RESET ROLE;
