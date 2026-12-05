SET ROLE planext4u_media_owner;

SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
LOCK TABLE media.bound_delivery_signature_erasure_jobs,media.bound_delivery_signature_erasure_approvals,
    media.bound_delivery_signature_erasure_requests,media.bound_delivery_signature_erasure_namespaces IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_requests)
        OR EXISTS (SELECT 1 FROM media.bound_delivery_signature_erasure_namespaces) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='bound delivery signature erasure provenance prevents downgrade';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION media.protect_ready_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_SIGNATURE' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND OLD.status='READY' AND OLD.lifecycle_state='READY' AND OLD.version=3
            AND NEW.status='DELETED' AND NEW.lifecycle_state='DELETED' AND NEW.version=4
            AND (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','updated_at'])=
                (to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','updated_at'])
            AND EXISTS (SELECT 1 FROM media.unused_delivery_signature_erasure_jobs j
                JOIN media.unused_delivery_signature_erasure_requests r ON r.change_id=j.request_id
                WHERE j.asset_id=OLD.id AND j.task_id::text=OLD.resource_id AND j.upload_expires_at=OLD.upload_expires_at
                  AND r.tenant_id=OLD.tenant_id AND r.country=OLD.country AND r.rider_id::text=OLD.owner_id
                  AND r.queued_at=NEW.updated_at AND j.attempts=0 AND j.last_status='QUEUED') THEN
            RETURN NEW;
        END IF;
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

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_signature_asset()
RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE origin media.delivery_signature_original_uploads%ROWTYPE;
BEGIN
    IF OLD.purpose='DELIVERY_SIGNATURE' THEN
        SELECT b.* INTO origin FROM media.delivery_signature_original_uploads b WHERE b.asset_id=OLD.id;
        IF FOUND THEN
            IF TG_OP='UPDATE' THEN
                IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
                IF OLD.status='PENDING' AND
                    (to_jsonb(OLD)-ARRAY['status','lifecycle_state','version','ready_at','updated_at','rejected_code'])=
                    (to_jsonb(NEW)-ARRAY['status','lifecycle_state','version','ready_at','updated_at','rejected_code']) AND
                    ((OLD.lifecycle_state='PENDING_UPLOAD' AND OLD.version=1 AND NEW.status='PENDING'
                        AND NEW.lifecycle_state='PENDING_SCAN' AND NEW.version=2 AND NEW.ready_at IS NULL
                        AND NEW.rejected_code IS NULL AND clock_timestamp()<origin.grant_expires_at)
                    OR (OLD.lifecycle_state='PENDING_SCAN' AND OLD.version=2 AND NEW.status='READY'
                        AND NEW.lifecycle_state='READY' AND NEW.version=3 AND NEW.ready_at=origin.sealed_at
                        AND NEW.rejected_code IS NULL AND NEW.updated_at=origin.sealed_at)
                    OR ((OLD.lifecycle_state,OLD.version) IN (('PENDING_UPLOAD',1),('PENDING_SCAN',2))
                        AND NEW.lifecycle_state=origin.terminal_state AND NEW.version=OLD.version+1 AND NEW.ready_at IS NULL
                        AND NEW.status=CASE origin.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
                        AND NEW.rejected_code IS NOT DISTINCT FROM origin.terminal_reason
                        AND NEW.updated_at=origin.closed_at)) THEN RETURN NEW; END IF;
            END IF;
            -- The existing single-bucket cleanup/rejection route cannot act
            -- on bound originals. A future namespace-aware owner must do so.
            RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery signature storage requires its bound namespace';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

DROP FUNCTION media.finish_bound_delivery_signature_erasure(uuid,uuid,integer,text,text,text,text,text);
DROP FUNCTION media.authorize_bound_delivery_signature_erasure_job(uuid,uuid,integer);
DROP FUNCTION media.claim_bound_delivery_signature_erasure(uuid,text,uuid,text,uuid,integer);
DROP FUNCTION media.bound_delivery_signature_erasure_status(uuid,text,text);
DROP FUNCTION media.enqueue_bound_delivery_signature_erasure(uuid,text,text,text,bigint,uuid,text,uuid,text);
DROP FUNCTION media.bound_delivery_signature_retention_days(uuid,text,uuid,text,bigint,uuid,text,uuid,text);
DROP FUNCTION media.bound_delivery_signature_erasure_ready(uuid,text,uuid,text,uuid,text);
DROP FUNCTION media.bound_delivery_signature_erasure_ready(uuid,text,uuid,text);
DROP FUNCTION media.bound_delivery_signature_tombstone_allowed(media.assets,media.assets);
DROP TABLE media.bound_delivery_signature_erasure_jobs,media.bound_delivery_signature_erasure_approvals,
    media.bound_delivery_signature_erasure_requests,media.bound_delivery_signature_erasure_namespaces;
DROP FUNCTION media.protect_bound_delivery_signature_erasure_history();
REVOKE USAGE ON SCHEMA media FROM planext4u_media_bound_erasure_runtime;

RESET ROLE;
