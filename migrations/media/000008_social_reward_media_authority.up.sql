SET ROLE planext4u_media_owner;
CREATE VIEW media.sealed_social_asset_authority AS SELECT id,tenant_id,country,owner_id,purpose,version,visual_processing_version,ready_at,duration_ms
 FROM media.assets WHERE status='READY' AND lifecycle_state='READY' AND classification='INTERNAL'
 AND purpose IN('SOCIAL_IMAGE','SOCIAL_VIDEO') AND visual_processing_version='visual-v1'
 AND object_key='tenants/'||tenant_id::text||'/owners/'||owner_id||'/media/'||id::text||'/visual-v1/'||checksum_sha256
 AND ready_at IS NOT NULL AND processed_at IS NOT NULL
 AND presentation_width BETWEEN 1 AND 4096 AND presentation_height BETWEEN 1 AND 4096
 AND presentation_width::bigint*presentation_height::bigint<=20000000
 AND((purpose='SOCIAL_VIDEO' AND content_type='video/mp4' AND duration_ms BETWEEN 1 AND 120000)OR(purpose='SOCIAL_IMAGE' AND content_type IN('image/jpeg','image/png') AND COALESCE(duration_ms,0)=0));
GRANT USAGE ON SCHEMA media TO planext4u_social_owner,planext4u_social_runtime;
GRANT SELECT ON media.sealed_social_asset_authority TO planext4u_social_owner,planext4u_social_runtime;
CREATE FUNCTION media.lock_social_reward_asset_mutation() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 IF OLD.purpose IN('SOCIAL_IMAGE','SOCIAL_VIDEO') THEN
  PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||OLD.tenant_id::text,0));
  PERFORM pg_advisory_xact_lock_shared(hashtextextended('telemetry:'||OLD.tenant_id::text,0));
  PERFORM pg_advisory_xact_lock(hashtextextended('social-audience:'||OLD.tenant_id::text||':'||OLD.country,0));
  IF TG_OP='UPDATE' AND(NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country OR NEW.owner_id<>OLD.owner_id OR NEW.purpose<>OLD.purpose)THEN RAISE EXCEPTION 'social media authority scope is immutable';END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER social_reward_asset_mutation BEFORE UPDATE OR DELETE ON media.assets FOR EACH ROW EXECUTE FUNCTION media.lock_social_reward_asset_mutation();
COMMENT ON VIEW media.sealed_social_asset_authority IS 'Current actual sealed private social visual authority only; no object keys, URLs, raw metadata or legacy unsealed READY rows.';
RESET ROLE;
