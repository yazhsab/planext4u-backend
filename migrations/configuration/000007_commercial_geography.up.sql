SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.commercial_geo_commands (
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 fingerprint char(64) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL,
 action text NOT NULL,target_id uuid NOT NULL,reason text NOT NULL,payload jsonb NOT NULL,created_at timestamptz NOT NULL,
 CHECK(requested_by<>approved_by)
);
CREATE TABLE configuration.vendor_geographic_reach (
 tenant_id uuid NOT NULL,country text NOT NULL,vendor_id uuid NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 city_id uuid NOT NULL,city_level integer NOT NULL DEFAULT 4 CHECK(city_level=4),active boolean NOT NULL,
 valid_until timestamptz NOT NULL,snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),
 PRIMARY KEY(tenant_id,country,vendor_id),
 FOREIGN KEY(tenant_id,country,city_id,city_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level)
);
CREATE TABLE configuration.delivery_geographic_locations (
 tenant_id uuid NOT NULL,country text NOT NULL,address_id uuid NOT NULL,customer_id uuid NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),city_id uuid NOT NULL,city_level integer NOT NULL DEFAULT 4 CHECK(city_level=4),
 active boolean NOT NULL,valid_until timestamptz NOT NULL,snapshot jsonb NOT NULL CHECK(jsonb_typeof(snapshot)='object'),
 PRIMARY KEY(tenant_id,country,address_id),
 FOREIGN KEY(tenant_id,country,city_id,city_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level)
);
CREATE TABLE configuration.commercial_geo_history (
 tenant_id uuid NOT NULL,country text NOT NULL,entity_kind text NOT NULL CHECK(entity_kind IN ('VENDOR','DELIVERY')),
 entity_id uuid NOT NULL,revision bigint NOT NULL,snapshot jsonb NOT NULL,superseded_at timestamptz NOT NULL,
 change_id text NOT NULL REFERENCES configuration.commercial_geo_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 PRIMARY KEY(tenant_id,country,entity_kind,entity_id,revision)
);
GRANT USAGE ON SCHEMA configuration TO planext4u_commerce_runtime;
GRANT SELECT ON configuration.geography_nodes,configuration.geography_postal_codes,
 configuration.vendor_geographic_reach,configuration.delivery_geographic_locations TO planext4u_commerce_runtime;
GRANT SELECT,INSERT ON configuration.vendor_geographic_reach,configuration.delivery_geographic_locations,
 configuration.commercial_geo_commands,configuration.commercial_geo_history TO planext4u_admin_runtime;
GRANT UPDATE(revision,city_id,active,valid_until,snapshot) ON configuration.vendor_geographic_reach TO planext4u_admin_runtime;
GRANT UPDATE(revision,city_id,active,valid_until,snapshot) ON configuration.delivery_geographic_locations TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.delivery_geographic_locations IS 'Governed geocoding evidence bound to an exact current address revision and content fingerprint; customer coordinates alone are never authority.';
RESET ROLE;
