SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION commerce.terminal_delivery_photo_unreferenced(uuid);
DROP TRIGGER terminal_delivery_photo_ambiguity_fence ON commerce.checkout_commands;
DROP FUNCTION commerce.protect_terminal_delivery_photo_ambiguity();
RESET ROLE;
