SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.geography_areas(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country text NOT NULL,kind text NOT NULL CHECK(kind IN('DISTRICT','NEIGHBORHOOD')),
 parent_geography_id uuid NOT NULL,parent_level integer GENERATED ALWAYS AS(CASE kind WHEN 'DISTRICT' THEN 3 ELSE 4 END) STORED,
 code text NOT NULL,name text NOT NULL,active boolean NOT NULL DEFAULT true,revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,id),UNIQUE(tenant_id,country,id,kind),UNIQUE(tenant_id,country,kind,parent_geography_id,code),
 FOREIGN KEY(tenant_id,country,parent_geography_id,parent_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level)
);
CREATE TABLE configuration.city_district_assignments(
 tenant_id uuid NOT NULL,country text NOT NULL,city_id uuid NOT NULL,city_level integer NOT NULL DEFAULT 4 CHECK(city_level=4),
 district_id uuid,district_kind text NOT NULL DEFAULT 'DISTRICT' CHECK(district_kind='DISTRICT'),revision bigint NOT NULL CHECK(revision>0),updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,city_id),
 FOREIGN KEY(tenant_id,country,city_id,city_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level),
 FOREIGN KEY(tenant_id,country,district_id,district_kind) REFERENCES configuration.geography_areas(tenant_id,country,id,kind)
);
CREATE TABLE configuration.classified_geo_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country text NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL CHECK(requested_by<>approved_by),
 action text NOT NULL,target_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,payload jsonb NOT NULL,before_snapshot jsonb NOT NULL,after_snapshot jsonb NOT NULL,created_at timestamptz NOT NULL
);
CREATE VIEW configuration.classified_city_geography AS
 SELECT c.tenant_id,c.country,c.id city_id,c.name city_name,c.revision city_revision,s.id state_id,s.name state_name,s.revision state_revision,s.zone_code,
 n.id country_id,n.name country_name,d.id district_id,d.name district_name,d.revision district_revision,a.revision assignment_revision
 FROM configuration.geography_nodes c
 JOIN configuration.geography_nodes s ON s.tenant_id=c.tenant_id AND s.country=c.country AND s.id=c.parent_id AND s.kind='STATE'
 JOIN configuration.geography_nodes n ON n.tenant_id=s.tenant_id AND n.country=s.country AND n.id=s.parent_id AND n.kind='COUNTRY'
 LEFT JOIN configuration.city_district_assignments a ON a.tenant_id=c.tenant_id AND a.country=c.country AND a.city_id=c.id
 LEFT JOIN configuration.geography_areas d ON d.tenant_id=c.tenant_id AND d.country=c.country AND d.id=a.district_id AND d.kind='DISTRICT' AND d.active AND d.parent_geography_id=s.id
 WHERE c.kind='CITY';
CREATE VIEW configuration.classified_geography_options AS
 SELECT tenant_id,country,id::text id,CASE kind WHEN 'COUNTRY' THEN 'NATIONAL' ELSE kind END kind,name,COALESCE(parent_id::text,'') parent_id,zone_code,revision FROM configuration.geography_nodes WHERE kind IN('COUNTRY','STATE','CITY')
 UNION ALL SELECT a.tenant_id,a.country,a.id::text,a.kind,a.name,a.parent_geography_id::text,''::text,a.revision FROM configuration.geography_areas a WHERE active
 UNION ALL SELECT DISTINCT s.tenant_id,s.country,'ZONE:'||s.zone_code,'ZONE',initcap(s.zone_code),s.parent_id::text,s.zone_code,1::bigint FROM configuration.geography_nodes s WHERE s.kind='STATE' AND s.zone_code<>'';
GRANT USAGE ON SCHEMA configuration TO planext4u_local_verticals_runtime;
GRANT SELECT ON configuration.classified_city_geography,configuration.classified_geography_options,configuration.geography_areas TO planext4u_local_verticals_runtime,planext4u_commerce_runtime,planext4u_admin_runtime;
GRANT SELECT,INSERT ON configuration.geography_areas,configuration.city_district_assignments,configuration.classified_geo_commands TO planext4u_admin_runtime;
GRANT UPDATE(name,active,revision,updated_at) ON configuration.geography_areas TO planext4u_admin_runtime;
GRANT UPDATE(district_id,revision,updated_at) ON configuration.city_district_assignments TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.geography_areas IS 'Explicit district and neighborhood boundaries complement the canonical country/state/city tree. Names never imply ancestry; deactivation and reparented cities fail closed.';
RESET ROLE;
