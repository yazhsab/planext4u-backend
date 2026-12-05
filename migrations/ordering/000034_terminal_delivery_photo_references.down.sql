SET ROLE planext4u_ordering_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION ordering.terminal_delivery_photo_unreferenced(uuid);
DROP TRIGGER terminal_delivery_photo_ambiguity_fence ON ordering.orders;
DROP TRIGGER terminal_delivery_photo_ambiguity_fence ON ordering.shipments;
DROP TRIGGER terminal_delivery_photo_ambiguity_fence ON ordering.idempotency_records;
DROP FUNCTION ordering.protect_terminal_delivery_photo_ambiguity();
RESET ROLE;
