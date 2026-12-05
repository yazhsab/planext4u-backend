SET ROLE planext4u_media_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
SELECT pg_advisory_xact_lock(hashtextextended('media-delivery-photo-storage-schema',0));
DROP FUNCTION media.expire_abandoned_delivery_photo_grants(uuid,uuid,text);
DROP INDEX media.delivery_photo_unclosed_grant_expiry_idx;
RESET ROLE;
