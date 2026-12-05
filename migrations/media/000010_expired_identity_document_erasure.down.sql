SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-erasure-schema-v10',0));
LOCK TABLE media.private_media_erasure_requests,media.private_media_erasure_reapprovals,media.private_media_erasure_jobs IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_jobs WHERE asset_version=3)
        OR EXISTS (SELECT 1 FROM media.private_media_erasure_requests GROUP BY tenant_id,country,owner_id HAVING count(*)>1) THEN
        RAISE EXCEPTION 'cannot discard expired identity document erasure authority';
    END IF;
END $$;
DROP FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION media.enqueue_private_media_erasure_v9(uuid,text,text,text,bigint,uuid,text)
    RENAME TO enqueue_private_media_erasure;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;
ALTER TABLE media.private_media_erasure_jobs DROP CONSTRAINT private_media_erasure_jobs_asset_version_check;
ALTER TABLE media.private_media_erasure_jobs ADD CONSTRAINT private_media_erasure_jobs_asset_version_check CHECK (asset_version=2);
ALTER TABLE media.private_media_erasure_requests ADD CONSTRAINT private_media_erasure_requests_tenant_id_country_owner_id_key UNIQUE (tenant_id,country,owner_id);
DROP INDEX media.private_media_erasure_requests_scope_idx;
DROP INDEX media.private_media_erasure_expired_candidates_idx;
DROP INDEX media.private_media_erasure_jobs_change_idx;
RESET ROLE;
