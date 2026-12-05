SET ROLE planext4u_commerce_owner;
SELECT pg_advisory_xact_lock(hashtextextended('media-private-delivery-signature-schema',0));
DROP FUNCTION commerce.lock_unused_delivery_photo_replay(uuid,text,uuid,uuid,uuid);
REVOKE USAGE ON SCHEMA commerce FROM planext4u_media_owner;
DROP TRIGGER private_delivery_photo_checkout_replay_fence ON commerce.checkout_commands;
DROP TRIGGER private_delivery_photo_checkout_replay_no_truncate ON commerce.checkout_commands;
DROP INDEX commerce.private_delivery_photo_checkout_replay_refs,commerce.private_delivery_photo_checkout_replay_order;
DROP FUNCTION commerce.protect_private_delivery_photo_checkout_replays(),commerce.private_delivery_photo_replay_locators(jsonb),
    commerce.private_delivery_photo_replay_uuid(jsonb);
RESET ROLE;
