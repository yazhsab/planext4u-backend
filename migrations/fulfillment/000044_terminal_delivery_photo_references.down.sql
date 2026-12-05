SET ROLE planext4u_fulfillment_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION fulfillment.terminal_delivery_photo_unreferenced(uuid,uuid);
DROP INDEX fulfillment.terminal_photo_malformed_replay, fulfillment.terminal_photo_malformed_outbox;
RESET ROLE;
