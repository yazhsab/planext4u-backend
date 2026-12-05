SET ROLE planext4u_media_owner;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_requests) THEN
        RAISE EXCEPTION 'cannot discard private media erasure authority';
    END IF;
END $$;
DROP FUNCTION media.private_media_erasure_ready();
DROP FUNCTION media.finish_private_media_erasure(uuid,uuid,integer,text);
DROP FUNCTION media.authorize_private_media_erasure_job(uuid,uuid,integer);
DROP FUNCTION media.claim_private_media_erasure(uuid,integer);
DROP FUNCTION media.private_media_erasure_status(uuid,text,text);
DROP FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text);
REVOKE USAGE ON SCHEMA media FROM planext4u_admin_runtime;
DROP TRIGGER protect_private_media_erasure_processing ON media.processing_jobs;
DROP TRIGGER protect_private_media_erasure_upload ON media.upload_sessions;
DROP FUNCTION media.protect_private_media_erasure_children();
DROP TRIGGER protect_private_media_erasure_asset ON media.assets;
DROP FUNCTION media.protect_private_media_erasure_asset();
DROP INDEX media.private_media_erasure_candidates_idx;
DROP INDEX media.private_media_erasure_upload_session_idx;
DROP TABLE media.private_media_erasure_jobs;
DROP TABLE media.private_media_erasure_reapprovals;
DROP TABLE media.private_media_erasure_requests;
DROP FUNCTION media.protect_private_media_erasure_history();
RESET ROLE;
