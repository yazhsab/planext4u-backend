SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.unused_delivery_signature_erasure_jobs,media.unused_delivery_signature_erasure_approvals,
    media.unused_delivery_signature_erasure_requests IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_requests) THEN
        RAISE EXCEPTION 'delivery signature erasure history prevents downgrade';
    END IF;
END $$;

DROP FUNCTION media.unused_delivery_signature_erasure_ready();
DROP FUNCTION media.finish_unused_delivery_signature_erasure(uuid,uuid,integer,text);
DROP FUNCTION media.authorize_unused_delivery_signature_erasure_job(uuid,uuid,integer);
DROP FUNCTION media.claim_unused_delivery_signature_erasure(uuid,integer);
DROP FUNCTION media.unused_delivery_signature_erasure_status(uuid,text,text);
DROP FUNCTION media.enqueue_unused_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text);
DROP FUNCTION media.unused_delivery_signature_retention_days(uuid,text,uuid,text,bigint,uuid,text);
DROP TRIGGER protect_unused_delivery_signature_erasure_upload ON media.upload_sessions;
DROP FUNCTION media.protect_unused_delivery_signature_erasure_upload();

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_SIGNATURE' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL) THEN
        IF TG_OP='DELETE' OR NEW IS DISTINCT FROM OLD THEN
            RAISE SQLSTATE 'P4M01' USING MESSAGE='ready delivery signature is retained';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF (OLD.purpose='DELIVERY_SIGNATURE' OR NEW.purpose='DELIVERY_SIGNATURE') AND
        (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_id,OLD.purpose,OLD.classification,OLD.resource_id,OLD.object_key)
        IS DISTINCT FROM
        (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_id,NEW.purpose,NEW.classification,NEW.resource_id,NEW.object_key) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature scope is immutable';
    END IF;
    IF OLD.purpose='DELIVERY_SIGNATURE' AND OLD.lifecycle_state IN ('REJECTED','EXPIRED','DELETED') AND
        (NEW.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED') OR NEW.status='READY' OR NEW.ready_at IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery signature cannot be made ready';
    END IF;
    RETURN NEW;
END $$;

DROP TABLE media.unused_delivery_signature_erasure_jobs,media.unused_delivery_signature_erasure_approvals,
    media.unused_delivery_signature_erasure_requests;
DROP FUNCTION media.protect_unused_delivery_signature_erasure_history();
DROP INDEX media.unused_delivery_signature_erasure_candidates_idx;

RESET ROLE;
