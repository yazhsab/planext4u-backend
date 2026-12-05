SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.organization_commands (
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 fingerprint char(64) NOT NULL,requested_by uuid NOT NULL,approved_by uuid NOT NULL,
 action text NOT NULL,target_id uuid NOT NULL,reason text NOT NULL,global_authority boolean NOT NULL,
 payload jsonb NOT NULL,created_at timestamptz NOT NULL,CHECK(requested_by<>approved_by)
);
CREATE TABLE configuration.geography_nodes (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country text NOT NULL,
 parent_id uuid,kind text NOT NULL,level integer NOT NULL,
 parent_level integer GENERATED ALWAYS AS(CASE WHEN level>1 THEN level-1 END) STORED,
 parent_country text GENERATED ALWAYS AS(CASE WHEN level=2 THEN '' ELSE country END) STORED,
 code text NOT NULL,name text NOT NULL,zone_code text NOT NULL DEFAULT '',latitude_microdegrees bigint,longitude_microdegrees bigint,
 radius_meters bigint NOT NULL DEFAULT 0 CHECK(radius_meters BETWEEN 0 AND 1000000),
 revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,id),UNIQUE(tenant_id,country,id,level),UNIQUE(tenant_id,country,kind,code),
 CHECK(level=CASE kind WHEN 'HQ' THEN 1 WHEN 'COUNTRY' THEN 2 WHEN 'STATE' THEN 3 WHEN 'CITY' THEN 4 ELSE 0 END),
 CHECK((level=1 AND country='' AND parent_id IS NULL AND code='GLOBAL') OR (level>1 AND country ~ '^[A-Z]{2}$' AND parent_id IS NOT NULL)),
 CHECK(level<>2 OR code=country),
 CHECK((level=3 AND zone_code IN ('','NORTH','EAST','WEST','SOUTH')) OR (level<>3 AND zone_code='')),
 CHECK((latitude_microdegrees IS NULL)=(longitude_microdegrees IS NULL)),
 CHECK(latitude_microdegrees BETWEEN -90000000 AND 90000000),CHECK(longitude_microdegrees BETWEEN -180000000 AND 180000000),
 CHECK(radius_meters=0 OR latitude_microdegrees IS NOT NULL),
 FOREIGN KEY(tenant_id,parent_country,parent_id,parent_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level)
);
CREATE UNIQUE INDEX organization_one_hq ON configuration.geography_nodes(tenant_id) WHERE level=1;
CREATE UNIQUE INDEX organization_one_country ON configuration.geography_nodes(tenant_id,country) WHERE level=2;
CREATE INDEX geography_parent ON configuration.geography_nodes(tenant_id,country,parent_id,id);
CREATE TABLE configuration.geography_postal_codes (
 tenant_id uuid NOT NULL,country text NOT NULL CHECK(country ~ '^[A-Z]{2}$'),postal_code text NOT NULL,node_id uuid NOT NULL,
 node_level integer NOT NULL DEFAULT 4 CHECK(node_level=4),PRIMARY KEY(tenant_id,country,postal_code),
 FOREIGN KEY(tenant_id,country,node_id,node_level) REFERENCES configuration.geography_nodes(tenant_id,country,id,level)
);
CREATE INDEX geography_postal_node ON configuration.geography_postal_codes(tenant_id,country,node_id,postal_code);
CREATE TABLE configuration.reporting_nodes (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country text NOT NULL CHECK(country ~ '^[A-Z]{2}$'),parent_id uuid,
 level integer NOT NULL CHECK(level BETWEEN 1 AND 12),
 parent_level integer GENERATED ALWAYS AS(CASE WHEN level>1 THEN level-1 END) STORED,
 role_code text NOT NULL,geography_id uuid NOT NULL,name text NOT NULL,
 direction text NOT NULL DEFAULT '',division_number integer NOT NULL DEFAULT 0,
 revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,id),UNIQUE(tenant_id,country,id,level),
 CHECK((level=1)=(parent_id IS NULL)),
 CHECK(role_code=CASE level WHEN 1 THEN 'NATIONAL_HEAD' WHEN 2 THEN 'ZONE_HEAD' WHEN 3 THEN 'STATE_HEAD' WHEN 4 THEN 'DIVISIONAL_HEAD'
 WHEN 5 THEN 'DISTRICT_HEAD' WHEN 6 THEN 'REGIONAL_HEAD' WHEN 7 THEN 'ZONAL_HEAD' WHEN 8 THEN 'MARKETING_MANAGER'
 WHEN 9 THEN 'AREA_MANAGER' WHEN 10 THEN 'FIELD_OFFICER' WHEN 11 THEN 'DELIVERY_BOY' WHEN 12 THEN 'END_USER' END),
 CHECK((level IN (2,6) AND direction IN ('N','E','W','S')) OR (level NOT IN (2,6) AND direction='')),
 CHECK((level=4 AND division_number BETWEEN 1 AND 4) OR (level<>4 AND division_number=0)),
 FOREIGN KEY(tenant_id,country,parent_id,parent_level) REFERENCES configuration.reporting_nodes(tenant_id,country,id,level),
 FOREIGN KEY(tenant_id,country,geography_id) REFERENCES configuration.geography_nodes(tenant_id,country,id)
);
CREATE UNIQUE INDEX organization_national_root ON configuration.reporting_nodes(tenant_id,country) WHERE level=1;
CREATE UNIQUE INDEX organization_state_district_head ON configuration.reporting_nodes(tenant_id,country,level,geography_id) WHERE level IN (3,5);
CREATE UNIQUE INDEX organization_news_direction ON configuration.reporting_nodes(tenant_id,country,parent_id,level,direction) WHERE level IN (2,6);
CREATE UNIQUE INDEX organization_four_divisions ON configuration.reporting_nodes(tenant_id,country,parent_id,division_number) WHERE level=4;
CREATE INDEX organization_reporting_parent ON configuration.reporting_nodes(tenant_id,country,parent_id,id);
CREATE TABLE configuration.reporting_memberships (
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country text NOT NULL CHECK(country ~ '^[A-Z]{2}$'),node_id uuid NOT NULL,identity_id uuid NOT NULL,
 is_primary boolean NOT NULL,valid_from timestamptz NOT NULL,valid_until timestamptz,
 revision bigint NOT NULL DEFAULT 1 CHECK(revision>0),created_at timestamptz NOT NULL,updated_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,id),CHECK(valid_until IS NULL OR valid_until>=valid_from),
 FOREIGN KEY(tenant_id,country,node_id) REFERENCES configuration.reporting_nodes(tenant_id,country,id)
);
CREATE INDEX organization_member_identity ON configuration.reporting_memberships(tenant_id,country,identity_id,valid_from,valid_until);
CREATE INDEX organization_member_node ON configuration.reporting_memberships(tenant_id,country,node_id,id);
CREATE TABLE configuration.organization_history (
 tenant_id uuid NOT NULL,country text NOT NULL,entity_kind text NOT NULL CHECK(entity_kind IN ('GEOGRAPHY','REPORTING_NODE','MEMBERSHIP')),
 entity_id uuid NOT NULL,revision bigint NOT NULL,snapshot jsonb NOT NULL,superseded_at timestamptz NOT NULL,
 change_id text NOT NULL REFERENCES configuration.organization_commands(change_id) DEFERRABLE INITIALLY DEFERRED,
 PRIMARY KEY(tenant_id,entity_kind,entity_id,revision)
);
GRANT USAGE ON SCHEMA configuration TO planext4u_admin_runtime;
GRANT SELECT,INSERT ON configuration.organization_commands,configuration.geography_nodes,configuration.reporting_nodes,
 configuration.reporting_memberships,configuration.organization_history TO planext4u_admin_runtime;
GRANT SELECT,INSERT,DELETE ON configuration.geography_postal_codes TO planext4u_admin_runtime;
GRANT UPDATE(parent_id,name,zone_code,latitude_microdegrees,longitude_microdegrees,radius_meters,revision,updated_at)
 ON configuration.geography_nodes TO planext4u_admin_runtime;
GRANT UPDATE(parent_id,name,geography_id,revision,updated_at) ON configuration.reporting_nodes TO planext4u_admin_runtime;
GRANT UPDATE(valid_until,revision,updated_at) ON configuration.reporting_memberships TO planext4u_admin_runtime;
COMMENT ON TABLE configuration.reporting_nodes IS 'PRD ordered twelve-level operational hierarchy. Reporting titles and membership never grant authentication or administrative capabilities.';
RESET ROLE;
