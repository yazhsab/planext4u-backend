SET ROLE planext4u_identity_owner;
CREATE TABLE identity.participant_profiles (
 tenant_id text NOT NULL, country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),
 identity_id text NOT NULL REFERENCES identity.identities(id),
 roles text[] NOT NULL CHECK(cardinality(roles) BETWEEN 1 AND 5 AND roles <@ ARRAY['RETAILER_OWNER','PROGRAM_SUPPORT','AREA_SALES_MANAGER','DISTRIBUTOR_SALES_REP','INVENTORY_ADMIN']::text[]),
 primary_role text NOT NULL CHECK(primary_role=ANY(roles)),
 status text NOT NULL CHECK(status IN('ONLINE','REGISTERED','REJECTED')),
 attributes jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(attributes)='object'),
 metrics jsonb NOT NULL DEFAULT '{}' CHECK(jsonb_typeof(metrics)='object'),
 revision bigint NOT NULL CHECK(revision>0),
 enrolled_at timestamptz NOT NULL, status_changed_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,identity_id),
 CHECK(length(tenant_id) BETWEEN 1 AND 128)
);
CREATE TABLE identity.participant_status_events (
 tenant_id text NOT NULL,country char(2) NOT NULL CHECK(country ~ '^[A-Z]{2}$'),identity_id text NOT NULL,
 revision bigint NOT NULL CHECK(revision>0),status text NOT NULL CHECK(status IN('ONLINE','REGISTERED','REJECTED')),
 effective_at timestamptz NOT NULL,verification_reference text NOT NULL DEFAULT '',change_id text NOT NULL,
 PRIMARY KEY(tenant_id,country,identity_id,revision),
 FOREIGN KEY(tenant_id,country,identity_id) REFERENCES identity.participant_profiles(tenant_id,country,identity_id),
 CHECK(length(verification_reference)<=160)
);
CREATE INDEX participant_status_history_idx ON identity.participant_status_events(tenant_id,country,identity_id,effective_at DESC,revision DESC);
CREATE TABLE identity.participant_commands (
 change_id text PRIMARY KEY,tenant_id text NOT NULL,country char(2) NOT NULL,
 requested_by text NOT NULL,approved_by text NOT NULL CHECK(approved_by<>requested_by),
 action text NOT NULL,target_id text NOT NULL,fingerprint char(64) NOT NULL,reason text NOT NULL,created_at timestamptz NOT NULL
);
CREATE VIEW identity.participant_operational_authority AS
 SELECT p.tenant_id,p.country,p.identity_id,p.status,p.status_changed_at,
 (p.status='ONLINE' AND i.disabled_at IS NULL AND i.tenant_id=p.tenant_id) AS operational_allowed
 FROM identity.participant_profiles p JOIN identity.identities i ON i.id=p.identity_id;
CREATE VIEW identity.participant_status_history AS
 SELECT tenant_id,country,identity_id,revision,status,effective_at FROM identity.participant_status_events;
-- Fixed SQL, an explicit search_path and boolean-only output avoid granting
-- source runtimes direct access to private identity/session/profile tables.
CREATE FUNCTION identity.participant_is_operational(tenant text,region text,subject text) RETURNS boolean
 LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 SELECT EXISTS(SELECT 1 FROM identity.identities i WHERE i.id=subject AND i.tenant_id=tenant AND i.disabled_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM identity.participant_profiles p WHERE p.tenant_id=tenant AND p.country=region AND p.identity_id=subject AND p.status<>'ONLINE')
 AND region ~ '^[A-Z]{2}$'
$$;
REVOKE ALL ON FUNCTION identity.participant_is_operational(text,text,text) FROM PUBLIC;
GRANT USAGE ON SCHEMA identity TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_supply_runtime,planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime,planext4u_bankverification_runtime,planext4u_notification_runtime,planext4u_transaction_runtime;
GRANT EXECUTE ON FUNCTION identity.participant_is_operational(text,text,text) TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_supply_runtime,planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime,planext4u_bankverification_runtime,planext4u_notification_runtime,planext4u_transaction_runtime;
GRANT SELECT ON identity.participant_operational_authority TO planext4u_admin_runtime,planext4u_commerce_runtime,planext4u_supply_runtime,planext4u_food_runtime,planext4u_booking_runtime,planext4u_fulfillment_runtime,planext4u_bankverification_runtime,planext4u_notification_runtime;
GRANT SELECT ON identity.participant_status_history TO planext4u_admin_runtime;
GRANT SELECT,INSERT ON identity.participant_profiles,identity.participant_status_events,identity.participant_commands TO planext4u_admin_runtime;
GRANT UPDATE(roles,primary_role,status,attributes,metrics,revision,status_changed_at,updated_at) ON identity.participant_profiles TO planext4u_admin_runtime;
RESET ROLE;
