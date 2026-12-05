SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.supplier_settlement_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country IN('IN','NG')),
 requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),reason text NOT NULL,
 fingerprint char(64) NOT NULL,policy_id uuid NOT NULL,created_at timestamptz NOT NULL
);
CREATE TABLE configuration.supplier_settlement_policies(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country IN('IN','NG')),
 source_kind text NOT NULL CHECK(source_kind IN('FOOD','BOOKING')),currency char(3) NOT NULL,
 version text NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 change_id text NOT NULL UNIQUE REFERENCES configuration.supplier_settlement_commands(change_id),
 snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),published_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,source_kind,version),UNIQUE(id,tenant_id,country,source_kind),
 CHECK(currency=CASE country WHEN 'IN' THEN 'INR' WHEN 'NG' THEN 'NGN' END)
);
CREATE TABLE configuration.supplier_settlement_heads(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,source_kind text NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),policy_id uuid NOT NULL,active boolean NOT NULL,
 PRIMARY KEY(tenant_id,country,source_kind),
 FOREIGN KEY(policy_id,tenant_id,country,source_kind) REFERENCES configuration.supplier_settlement_policies(id,tenant_id,country,source_kind)
);
CREATE FUNCTION configuration.lock_supplier_policy_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended('supplier-policy:'||OLD.tenant_id::text||':'||OLD.country||':'||OLD.source_kind,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;
 IF NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.source_kind<>OLD.source_kind THEN RAISE EXCEPTION 'supplier policy scope is immutable';END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER supplier_policy_mutation BEFORE UPDATE OR DELETE ON configuration.supplier_settlement_heads FOR EACH ROW EXECUTE FUNCTION configuration.lock_supplier_policy_mutation();
GRANT USAGE ON SCHEMA configuration TO planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime;
GRANT SELECT ON configuration.supplier_settlement_policies,configuration.supplier_settlement_heads TO planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime,planext4u_admin_runtime;
GRANT SELECT ON configuration.vendor_geographic_reach TO planext4u_food_runtime,planext4u_booking_runtime;
GRANT SELECT,INSERT ON configuration.supplier_settlement_commands,configuration.supplier_settlement_policies,configuration.supplier_settlement_heads TO planext4u_admin_runtime;
GRANT UPDATE(revision,policy_id,active) ON configuration.supplier_settlement_heads TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.supplier_settlement_policies IS 'Immutable dual-approved supplier agreements. New authorizations freeze purchased payee/tier/rates; no historical policy backfill.';
RESET ROLE;
