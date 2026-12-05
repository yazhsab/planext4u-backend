SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-erasure-schema-v11',0));
LOCK TABLE media.private_media_erasure_requests,media.private_media_erasure_reapprovals,media.private_media_erasure_jobs IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.private_media_erasure_jobs WHERE asset_version=4) THEN
        RAISE EXCEPTION 'cannot discard ready identity document erasure authority';
    END IF;
END $$;

DROP FUNCTION media.claim_private_media_erasure(uuid,integer);
DROP FUNCTION media.authorize_private_media_erasure_job(uuid,uuid,integer);
DROP FUNCTION media.finish_private_media_erasure(uuid,uuid,integer,text);
DROP FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text);
ALTER FUNCTION media.claim_private_media_erasure_before_v11(uuid,integer)
    RENAME TO claim_private_media_erasure;
ALTER FUNCTION media.authorize_private_media_erasure_job_before_v11(uuid,uuid,integer)
    RENAME TO authorize_private_media_erasure_job;
ALTER FUNCTION media.finish_private_media_erasure_before_v11(uuid,uuid,integer,text)
    RENAME TO finish_private_media_erasure;
ALTER FUNCTION media.enqueue_private_media_erasure_before_v11(uuid,text,text,text,bigint,uuid,text)
    RENAME TO enqueue_private_media_erasure;
GRANT EXECUTE ON FUNCTION media.claim_private_media_erasure(uuid,integer),
    media.authorize_private_media_erasure_job(uuid,uuid,integer),
    media.finish_private_media_erasure(uuid,uuid,integer,text) TO planext4u_media_runtime;
GRANT EXECUTE ON FUNCTION media.enqueue_private_media_erasure(uuid,text,text,text,bigint,uuid,text) TO planext4u_admin_runtime;

DROP FUNCTION media.claim_private_media_erasure_v11(uuid,integer);
DROP FUNCTION media.authorize_private_media_erasure_job_v11(uuid,uuid,integer);
DROP FUNCTION media.finish_private_media_erasure_v11(uuid,uuid,integer,text);
DROP FUNCTION media.private_media_erasure_ready_v11();
DROP FUNCTION media.finish_private_media_erasure_cohort(uuid,uuid,integer,text,boolean);
DROP FUNCTION media.authorize_private_media_erasure_cohort(uuid,uuid,integer,boolean);
DROP FUNCTION media.claim_private_media_erasure_cohort(uuid,integer,boolean);
DROP FUNCTION media.enqueue_private_media_erasure_v11(uuid,text,text,text,bigint,uuid,text);
DROP TRIGGER require_ready_identity_document_reapproval ON media.private_media_erasure_reapprovals;
DROP FUNCTION media.require_ready_identity_document_reapproval();
DROP FUNCTION media.ready_identity_document_approval_authority();
DROP FUNCTION media.lock_unreferenced_ready_identity_document(uuid);
DROP FUNCTION media.ready_identity_document_reference_authorities();
DROP FUNCTION media.private_identity_document_reference_allowed(uuid);
DROP VIEW media.private_identity_document_reference_guard_installed;
REVOKE USAGE ON SCHEMA media FROM planext4u_supply_owner,planext4u_fulfillment_owner;
ALTER TABLE media.private_media_erasure_jobs DROP CONSTRAINT private_media_erasure_jobs_asset_version_check;
ALTER TABLE media.private_media_erasure_jobs ADD CONSTRAINT private_media_erasure_jobs_asset_version_check CHECK (asset_version IN (2,3));
DROP INDEX media.private_media_erasure_ready_identity_candidates_idx;

RESET ROLE;
