SET ROLE planext4u_fulfillment_owner;
-- Additive tables preserve the original data for a controlled runtime cutover.
CREATE TABLE fulfillment.scoped_rider_locations (
 tenant_id uuid NOT NULL, country char(2) NOT NULL, rider_identity_id uuid NOT NULL,
 sequence bigint NOT NULL CHECK (sequence>0), latitude double precision NOT NULL,
 longitude double precision NOT NULL, accuracy_m double precision NOT NULL,
 updated_at timestamptz NOT NULL, expires_at timestamptz NOT NULL,
 PRIMARY KEY (tenant_id,country,rider_identity_id)
);
INSERT INTO fulfillment.scoped_rider_locations
 SELECT tenant_id,country,rider_identity_id,sequence,latitude,longitude,accuracy_m,updated_at,expires_at
 FROM fulfillment.rider_locations;
CREATE TABLE fulfillment.scoped_offline_commands (
 tenant_id uuid NOT NULL, country char(2) NOT NULL, rider_identity_id uuid NOT NULL,
 device_sequence bigint NOT NULL CHECK (device_sequence>0), command_id text NOT NULL,
 kind text NOT NULL, status text NOT NULL, result jsonb NOT NULL,
 processed_at timestamptz NOT NULL, request_fingerprint text,
 PRIMARY KEY (tenant_id,country,rider_identity_id,device_sequence),
 UNIQUE (tenant_id,country,rider_identity_id,command_id)
);
-- Do not infer ownership when a historical identity has zero/multiple scopes.
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM fulfillment.offline_commands o WHERE
  (SELECT count(*) FROM fulfillment.rider_profiles r WHERE r.rider_identity_id=o.rider_identity_id) <> 1)
 THEN RAISE EXCEPTION 'offline recovery scope is ambiguous or missing; reconcile historic rider records before migration'; END IF;
END $$;
INSERT INTO fulfillment.scoped_offline_commands
 SELECT r.tenant_id,r.country,o.rider_identity_id,o.device_sequence,o.command_id,o.kind,o.status,o.result,o.processed_at,NULL
 FROM fulfillment.offline_commands o JOIN fulfillment.rider_profiles r ON r.rider_identity_id=o.rider_identity_id;
GRANT SELECT,INSERT,UPDATE ON fulfillment.scoped_rider_locations TO planext4u_fulfillment_runtime;
GRANT SELECT,INSERT ON fulfillment.scoped_offline_commands TO planext4u_fulfillment_runtime;
COMMENT ON COLUMN fulfillment.scoped_offline_commands.request_fingerprint IS 'Digest of the complete offline command; legacy records with no digest cannot be replayed as trusted commands.';
RESET ROLE;
