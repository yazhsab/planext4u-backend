SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM media.unused_delivery_photo_tombstones) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo tombstone history prevents reversal';
    END IF;
END $$;
DROP FUNCTION media.unused_delivery_photo_tombstone_status(uuid,text,text);
DROP FUNCTION media.execute_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint);
DROP FUNCTION media.unused_delivery_photo_tombstone_ready();
DROP FUNCTION media.reserve_unused_delivery_photo_tombstone(uuid,text,uuid,text,bigint,uuid,text,uuid,uuid,uuid,uuid,uuid,bigint);
REVOKE USAGE ON SCHEMA media FROM planext4u_commerce_owner,planext4u_ordering_owner;
DROP FUNCTION media.untombstoned_delivery_photo_reference(uuid),media.has_unused_delivery_photo_tombstone_history();
DROP VIEW media.unused_delivery_photo_tombstone_guard_installed;
DROP TRIGGER protect_unused_delivery_photo_upload ON media.upload_sessions;
DROP FUNCTION media.protect_unused_delivery_photo_upload();
CREATE OR REPLACE FUNCTION media.protect_ready_delivery_photo_asset()
RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF OLD.purpose='DELIVERY_PHOTO' AND
        (OLD.status='READY' OR OLD.lifecycle_state='READY' OR OLD.ready_at IS NOT NULL
            OR OLD.processed_at IS NOT NULL OR OLD.private_processing_version IS NOT NULL) THEN
        IF TG_OP='UPDATE' AND NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
        RAISE SQLSTATE 'P4M01' USING MESSAGE='ready delivery photo is retained';
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF (OLD.purpose='DELIVERY_PHOTO' OR NEW.purpose='DELIVERY_PHOTO') AND
        (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_id,OLD.purpose,OLD.classification,OLD.resource_id)
        IS DISTINCT FROM
        (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_id,NEW.purpose,NEW.classification,NEW.resource_id) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='delivery photo scope is immutable';
    END IF;
    IF OLD.purpose='DELIVERY_PHOTO' AND OLD.lifecycle_state IN ('REJECTED','EXPIRED','DELETED') AND
        (NEW.lifecycle_state NOT IN ('REJECTED','EXPIRED','DELETED') OR NEW.status='READY' OR NEW.ready_at IS NOT NULL
            OR NEW.processed_at IS NOT NULL OR NEW.private_processing_version IS NOT NULL) THEN
        RAISE SQLSTATE 'P4M01' USING MESSAGE='terminal delivery photo cannot be made ready';
    END IF;
    RETURN NEW;
END $$;
DROP TABLE media.unused_delivery_photo_tombstones;
DROP FUNCTION media.protect_unused_delivery_photo_tombstone();
RESET ROLE;
