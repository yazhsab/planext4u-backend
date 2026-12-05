SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION fulfillment.lock_unused_delivery_photo_source(uuid,text,uuid,uuid,uuid,uuid,uuid,uuid);
RESET ROLE;
