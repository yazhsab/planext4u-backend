SET ROLE planext4u_configuration_owner;
CREATE TABLE configuration.audience_groups(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 name text NOT NULL CHECK(char_length(name) BETWEEN 1 AND 160),kind text NOT NULL CHECK(kind IN('STATIC','DYNAMIC')),enabled boolean NOT NULL,
 rule jsonb NOT NULL CHECK(jsonb_typeof(rule)='object'),schedule_seconds integer NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),membership_revision bigint NOT NULL DEFAULT 0 CHECK(membership_revision>=0),
 computed_revision bigint NOT NULL DEFAULT 0 CHECK(computed_revision>=0 AND computed_revision<=revision),
 last_computed_at timestamptz,next_run_at timestamptz,last_error_code text NOT NULL DEFAULT '',updated_at timestamptz NOT NULL,
 UNIQUE(id,tenant_id,country),
 CHECK((kind='STATIC' AND schedule_seconds=0 AND next_run_at IS NULL) OR(kind='DYNAMIC' AND schedule_seconds BETWEEN 60 AND 86400))
);
CREATE INDEX audience_due_idx ON configuration.audience_groups(next_run_at,id) WHERE enabled AND kind='DYNAMIC';
CREATE TABLE configuration.audience_members(
 audience_id uuid NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL,identity_id text NOT NULL,added_at timestamptz NOT NULL,
 PRIMARY KEY(audience_id,identity_id),FOREIGN KEY(audience_id,tenant_id,country) REFERENCES configuration.audience_groups(id,tenant_id,country)
);
CREATE TABLE configuration.audience_membership_events(
 audience_id uuid NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL,generation bigint NOT NULL,identity_id text NOT NULL,
 action text NOT NULL CHECK(action IN('ADDED','REMOVED')),computed_at timestamptz NOT NULL,change_id text NOT NULL,
 PRIMARY KEY(audience_id,generation,identity_id),FOREIGN KEY(audience_id,tenant_id,country) REFERENCES configuration.audience_groups(id,tenant_id,country)
);
CREATE TABLE configuration.audience_runs(
 id uuid PRIMARY KEY,audience_id uuid NOT NULL,tenant_id uuid NOT NULL,country char(2) NOT NULL,
 rule_revision bigint NOT NULL,generation bigint NOT NULL,status text NOT NULL CHECK(status IN('SUCCEEDED','FAILED')),
 member_count integer NOT NULL,added_count integer NOT NULL,removed_count integer NOT NULL,error_code text NOT NULL DEFAULT '',
 change_id text NOT NULL,computed_at timestamptz NOT NULL,
 FOREIGN KEY(audience_id,tenant_id,country) REFERENCES configuration.audience_groups(id,tenant_id,country)
);
CREATE TABLE configuration.audience_commands(
 change_id text PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,requested_by text NOT NULL,approved_by text NOT NULL CHECK(approved_by<>requested_by),
 action text NOT NULL,target_id uuid NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL
);
GRANT SELECT,INSERT ON configuration.audience_groups,configuration.audience_members,configuration.audience_membership_events,configuration.audience_runs,configuration.audience_commands TO planext4u_admin_runtime;
GRANT UPDATE(name,enabled,rule,schedule_seconds,revision,membership_revision,computed_revision,last_computed_at,next_run_at,last_error_code,updated_at) ON configuration.audience_groups TO planext4u_admin_runtime;
GRANT DELETE ON configuration.audience_members TO planext4u_admin_runtime;
RESET ROLE;
