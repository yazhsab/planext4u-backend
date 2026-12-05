DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM media.assets WHERE visual_processing_version IS NOT NULL OR private_processing_version IS NOT NULL) OR EXISTS(SELECT 1 FROM media.processing_jobs) THEN
  RAISE EXCEPTION 'cannot discard sealed visual processing proof';
 END IF;
END $$;
DROP TABLE media.processing_jobs;
ALTER TABLE media.assets DROP COLUMN duration_ms,DROP COLUMN visual_processing_version,DROP COLUMN private_processing_version,DROP COLUMN processing_source_sha256;
