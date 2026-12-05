SET ROLE planext4u_media_owner;
ALTER TABLE media.assets
 ADD COLUMN visual_processing_version text CHECK(visual_processing_version IS NULL OR visual_processing_version='visual-v1'),
 ADD COLUMN duration_ms bigint CHECK(duration_ms IS NULL OR duration_ms BETWEEN 1 AND 120000),
 ADD COLUMN private_processing_version text CHECK(private_processing_version IS NULL OR private_processing_version='private-v1'),
 ADD COLUMN processing_source_sha256 char(64) CHECK(processing_source_sha256 IS NULL OR processing_source_sha256 ~ '^[a-f0-9]{64}$');
CREATE TABLE media.processing_jobs (
 asset_id uuid PRIMARY KEY REFERENCES media.assets(id),
 tenant_id uuid NOT NULL,
 country char(2) NOT NULL,
 owner_id text NOT NULL,
 attempts integer NOT NULL DEFAULT 0 CHECK(attempts>=0),
 next_attempt_at timestamptz NOT NULL,
 lease_token uuid,
 lease_until timestamptz,
 completed_at timestamptz,
 created_at timestamptz NOT NULL,
 CHECK((lease_token IS NULL)=(lease_until IS NULL))
);
CREATE INDEX media_processing_due ON media.processing_jobs(next_attempt_at,asset_id) WHERE completed_at IS NULL;
GRANT SELECT,INSERT,UPDATE ON media.processing_jobs TO planext4u_media_runtime;
COMMENT ON COLUMN media.assets.visual_processing_version IS 'Actual decode/reencode or video transcode to sealed content-addressed object; historical READY/processed_at alone is insufficient proof. No backfill.';
RESET ROLE;
