SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));

DO $$
BEGIN
    LOCK TABLE media.terminal_photo_restore_reconciliations IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM media.terminal_photo_restore_reconciliations WHERE replayed_at IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal photo replay history requires its authority';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION media.protect_bound_delivery_photo_child() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE target uuid; a media.assets%ROWTYPE; b media.delivery_photo_uploads%ROWTYPE; observed timestamptz:=clock_timestamp();
BEGIN
    IF TG_OP='DELETE' THEN target:=OLD.asset_id; ELSE target:=NEW.asset_id; END IF;
    SELECT * INTO a FROM media.assets WHERE id=target FOR SHARE NOWAIT;
    IF NOT FOUND THEN
        IF TG_OP='DELETE' THEN RETURN OLD; END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='photo child requires a visible parent';
    END IF;
    IF a.purpose='DELIVERY_PHOTO' AND a.country='IN' THEN
        IF current_setting('transaction_isolation')<>'read committed' THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo child authority must be current'; END IF;
        SELECT * INTO b FROM media.delivery_photo_uploads WHERE asset_id=target;
        IF FOUND THEN
            IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
            IF TG_TABLE_NAME='upload_sessions' AND TG_OP='UPDATE' AND OLD.completed_at IS NULL AND NEW.completed_at=COALESCE(b.sealed_at,b.closed_at)
                AND (to_jsonb(OLD)-'completed_at')=(to_jsonb(NEW)-'completed_at') THEN RETURN NEW; END IF;
            IF TG_TABLE_NAME='processing_jobs' THEN
                IF TG_OP='INSERT' AND a.lifecycle_state='PENDING_SCAN' AND a.version=2 AND b.queued_at IS NOT NULL AND b.closed_at IS NULL
                    AND NEW.asset_id=b.asset_id AND NEW.tenant_id=b.tenant_id AND NEW.country=b.country AND NEW.owner_id=b.rider_id::text
                    AND NEW.attempts=0 AND NEW.completed_at IS NULL AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL THEN RETURN NEW; END IF;
                IF TG_OP='UPDATE' AND OLD.completed_at IS NULL AND
                    (OLD.asset_id,OLD.tenant_id,OLD.country,OLD.owner_id)=(b.asset_id,b.tenant_id,b.country,b.rider_id::text) THEN
                    IF a.lifecycle_state='PENDING_SCAN' AND a.version=2 AND b.sealed_at IS NULL AND b.closed_at IS NULL THEN
                        IF OLD.next_attempt_at<=observed AND (OLD.lease_until IS NULL OR OLD.lease_until<=observed) AND NEW.attempts=OLD.attempts+1
                            AND NEW.lease_token IS NOT NULL AND NEW.lease_until>observed AND NEW.lease_until<=observed+interval '3 minutes'
                            AND (to_jsonb(OLD)-ARRAY['attempts','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['attempts','lease_token','lease_until']) THEN RETURN NEW; END IF;
                        IF OLD.lease_token IS NOT NULL AND OLD.lease_until>observed AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL AND NEW.next_attempt_at>=observed
                            AND (to_jsonb(OLD)-ARRAY['next_attempt_at','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['next_attempt_at','lease_token','lease_until']) THEN RETURN NEW; END IF;
                    END IF;
                    IF OLD.lease_token IS NOT NULL AND OLD.lease_until>observed AND NEW.completed_at=COALESCE(b.sealed_at,b.closed_at) AND NEW.completed_at<=OLD.lease_until
                        AND NEW.lease_token IS NULL AND NEW.lease_until IS NULL AND (to_jsonb(OLD)-ARRAY['completed_at','lease_token','lease_until'])=(to_jsonb(NEW)-ARRAY['completed_at','lease_token','lease_until']) THEN RETURN NEW; END IF;
                END IF;
            END IF;
            RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage child is protected';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF; RETURN NEW;
EXCEPTION WHEN lock_not_available OR serialization_failure THEN RAISE SQLSTATE 'P4M01' USING MESSAGE='photo storage child authority unavailable';
END $$;

CREATE OR REPLACE FUNCTION media.terminal_photo_restore_receipts_ready(
    p_tenant uuid,p_country text,p_namespace uuid,p_descriptor text,p_expected text)
RETURNS boolean LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(p_country='IN' AND (p_expected='' OR p_expected ~ '^[0-9a-f]{64}$')
        AND EXISTS(SELECT FROM media.delivery_photo_storage_namespaces n
            WHERE (n.id,n.tenant_id,n.country,n.descriptor_sha256)=(p_namespace,p_tenant,p_country,p_descriptor))
        AND (SELECT count(*)<=16384 AND COALESCE(bool_and(
                a.id IS NOT NULL AND b.asset_id IS NOT NULL AND u.id IS NOT NULL),true)
            AND COALESCE(encode(sha256(convert_to(string_agg(
                t.asset_id::text||':'||t.verification_sha256,chr(10) ORDER BY t.asset_id),'UTF8')),'hex'),'')=p_expected
            FROM media.terminal_photo_restore_reconciliations t
            LEFT JOIN media.delivery_photo_uploads b ON b.asset_id=t.asset_id
                AND (b.tenant_id,b.country,b.namespace_id,b.rider_id,b.task_id,b.terminal_state,b.closed_at)
                    =(t.tenant_id,t.country,t.namespace_id,t.owner_id,t.task_id,t.terminal_state,t.closed_at)
                AND b.sealed_at IS NULL AND b.derived_version_id IS NULL
            LEFT JOIN media.assets a ON a.id=b.asset_id
                AND (a.tenant_id,a.country,a.owner_id,a.resource_id,a.lifecycle_state,a.version,a.updated_at)
                    =(t.tenant_id,t.country,t.owner_id::text,t.task_id::text,t.terminal_state,t.asset_revision,t.closed_at)
                AND (a.object_key,a.checksum_sha256,a.content_type,a.size_bytes,a.created_at,a.upload_expires_at)
                    =(b.original_key,b.grant_checksum_sha256,b.grant_content_type,b.grant_size_bytes,b.grant_created_at,b.grant_expires_at)
                AND a.status=CASE t.terminal_state WHEN 'REJECTED' THEN 'QUARANTINED' ELSE 'DELETED' END
                AND a.rejected_code IS NOT DISTINCT FROM b.terminal_reason
                AND a.purpose='DELIVERY_PHOTO' AND a.classification='CONFIDENTIAL'
                AND a.ready_at IS NULL AND a.processed_at IS NULL
                AND a.private_processing_version IS NULL AND a.visual_processing_version IS NULL
            LEFT JOIN media.upload_sessions u ON u.id=b.asset_id AND u.asset_id=b.asset_id
                AND (u.created_at,u.expires_at,u.completed_at)=(b.grant_created_at,b.grant_expires_at,b.closed_at)
            WHERE (t.tenant_id,t.country,t.namespace_id)=(p_tenant,p_country,p_namespace)),false);
$$;

ALTER TABLE media.terminal_photo_restore_reconciliations DROP COLUMN replayed_at;

RESET ROLE;
